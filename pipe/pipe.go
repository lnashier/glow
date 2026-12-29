// Package pipe builds type-safe data pipelines.
//
//	p := pipe.New()
//	total := pipe.Read(p, readLines).    // Stream[string]
//		Map(splitWords, pipe.Replicas(4)). // Stream[Word]
//		Filter(isLong).                    // Stream[Word]
//		Count()                            // *Result[int]
//
//	if err := p.Run(ctx); err != nil {
//		return err
//	}
//	fmt.Println(total.Value())
//
// Each step returns a [Stream] of its output type. Use a stream more than once to send all of its data to several steps, and
// [Merge] to join streams. Steps receive the same values, not copies, so a step must not change a slice, map or pointer that
// another step receives too.
//
// A step processes one item at a time and keeps the order. With [Replicas], it processes several at a time, and the order is
// lost. It is also lost between the streams joined by [Merge].
//
// An error returned by a step ends the run. Use [Retry] to try again, and [TryMap] or [TryCapture] to set failed items aside.
//
// A panic in a function is not recovered, and crashes the program.
//
// # Queues
//
// Use [Consume] instead of [Read] to lose nothing in a crash. It works with any [Source] that can deliver an item again, such as a
// [Queue]. [Through] puts a queue in the middle of a pipeline, so that a crash doesn't repeat an expensive step.
//
// Package [github.com/lnashier/glow/pipe/diskqueue] keeps a queue on the local disk, and
// [github.com/lnashier/glow/pipe/memqueue] in memory, for tests. Bring your own for everything else.
//
// Several processes can share a queue and the work. [Pipeline.RunParts] runs only a part of a pipeline, [PartitionBy] keeps items
// that belong together in one process, and [RateLimiter] shares a limit.
//
// # Options
//
// Options of package glow configure the pipeline, for example [glow.StopOnDone] and [glow.StopGracetime] for a graceful stop.
package pipe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

var (
	// ErrUnusedStream is returned when a stream goes nowhere, as its data would be lost.
	ErrUnusedStream = errors.New("stream is not used")
	// ErrBadOption is returned when a step can't work the way it is set up: an option has a wrong value or belongs to another
	// step, or something that the step needs is missing. The text tells which step it is, and what is wrong.
	//
	// It is a mistake in the program. Nearly always, Run returns it before any data is read. Only what a [Source] delivers can't
	// be checked that early.
	ErrBadOption = errors.New("bad option")
	// ErrOtherPipeline is returned when [Merge] gets streams of different pipelines.
	ErrOtherPipeline = errors.New("stream belongs to another pipeline")
	// ErrAlreadyBuilt is returned when a step is added after the pipeline was run or drawn.
	ErrAlreadyBuilt = errors.New("pipeline is already built")
)

// Emit sends an item to the next steps. It returns false when the step should stop emitting and return.
//
// Don't call it after the function of the step has returned: the item is dropped, and counted in [StepStats]. Wait for the
// goroutines that the function has started.
type Emit[T any] = typed.Emit[T]

// Pipeline is a set of connected steps. Create one with [New], add steps starting with [Read], then call [Pipeline.Run].
// Add steps from a single goroutine.
type Pipeline struct {
	net   *glow.Network
	runMu sync.Mutex // allows one run at a time

	mu    sync.Mutex // guards the fields below
	steps []*step
	count int // number of steps added by the user
	built bool
	errs  []error
	parts map[*step]string // name of the part that a step belongs to

	// These are set before the nodes start
	hops    map[string]*hop // for nodes that get items from Consume
	current *run
	idle    map[string]bool // nodes that have nothing to do in the current run
}

// step is a part of the pipeline. It has one node for each replica.
type step struct {
	key       string
	replicas  int
	upstream  []*step
	behind    *step // the step that publishes to the queue that this one receives from, only for Through
	consumers int   // number of steps using the data of this step
	terminal  bool  // set if the step doesn't send data

	sink     bool // set if the step has work to do even if its data is not needed
	optional bool // set if the upstream step can stop even if this one still needs data
	demand   atomic.Pointer[demand]

	bufferSet bool
	buffer    int

	callable bool // set if the step supports options about the calls of its function: Retry and Rate
	retry    bool // set if retries are requested
	retries  int
	delay    func(retry int) time.Duration
	limits   []*limiter
	limiters []Limiter

	keyed      bool // set if the step makes batches by key
	maxOpenSet bool
	maxOpen    int

	consume     bool // set if the step reads from a Source
	partSet     bool
	partName    string
	queue       Queue // read by the step, nil if its Source is not a Queue
	publishes   bool  // set if the step is the first one of Through
	headersSet  bool
	headers     func(context.Context) map[string]string // for messages published by Through
	partitioned bool
	partition   any // func(T) string, sets the key of messages published by Through
	inFlightSet bool
	inFlight    int
	intake      atomic.Pointer[intake] // of the current run
	ackFailed   atomic.Int64
	lost        atomic.Int64

	ackTimeoutSet bool
	ackTimeout    time.Duration
	uncounted     bool // set if Redeliver tells the source not to count the attempt
	needsRelease  bool // set if an item can get to Redeliver
	returnedMu    sync.Mutex
	returned      map[string]int // how often items were given back uncounted
	tracked       bool           // set if the step gets items from Consume
	redeliver     bool           // set if the step gives items back to the Source
	counts        bool           // set if the step needs the number of deliveries
	batches       bool           // set if the step makes batches
	makes         string         // key used in the IDs of items made by the step, empty if it only passes them on
	endless       bool           // set if the step may hold back items without a time limit

	part   bool     // set if the step is a part of another one
	meters []*meter // one for each replica

	// add adds the node of one replica. m is nil if the step is a part of another one.
	add func(key string, m *meter, opt ...glow.NodeOpt) error
	// begin is called before a run, and complete after a run without errors
	begin    func()
	complete func()
}

// StepOpt configures a step.
type StepOpt func(*step)

// Key names the step in errors, metrics and drawings. It must be unique in the pipeline.
// By default, a step is named after its position and kind, such as step2-map.
func Key(k string) StepOpt {
	return func(s *step) {
		s.key = k
	}
}

// Replicas lets the step process up to n items at the same time. Each item is still processed once.
// The function of the step must be safe for concurrent use, and items can leave the step in a different order.
func Replicas(n int) StepOpt {
	return func(s *step) {
		s.replicas = n
	}
}

// Buffer lets up to n items wait in front of the step while it is busy. By default, the previous step waits until the item
// is taken.
//
// Use it when a step is slow only now and then, so that the other steps can go on meanwhile. It doesn't help when a step is
// always slow, use [Replicas] then. The replicas of the step share the buffer. When the input comes from several nodes, such
// as the replicas of the previous step, it is divided between them and rounded up.
//
// Items in the buffer are in progress, so they are dropped when the pipeline is stopped without a grace period.
func Buffer(n int) StepOpt {
	return func(s *step) {
		s.bufferSet = true
		s.buffer = n
	}
}

// New creates an empty pipeline.
func New(opt ...glow.NetworkOpt) *Pipeline {
	p := &Pipeline{hops: make(map[string]*hop)}
	p.net = glow.New(append([]glow.NetworkOpt{glow.Middleware(p.track)}, opt...)...)
	return p
}

// Run runs the pipeline, and blocks until all the input is processed, a step fails, or the pipeline is stopped.
//
// It first checks the steps, and returns all mistakes at once without reading any data. After that, it returns the same
// errors as [glow.Network.Start]. If a step fails, that is a [glow.NodeError] with the key of the step.
//
// A pipeline can run more than once, and results start from zero each time. They are available only when Run returns nil, and
// are partial if the pipeline was stopped. If the pipeline is already running, Run waits for that run to end first.
func (p *Pipeline) Run(ctx context.Context) error {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	steps, err := p.build()
	if err != nil {
		return err
	}
	return p.run(ctx, steps, steps)
}

// run runs some of the steps. The others get no data, because the first steps of their part do nothing.
func (p *Pipeline) run(ctx context.Context, all, steps []*step) error {
	expect(all)
	for _, s := range all {
		if s.begin != nil {
			s.begin()
		}
	}
	p.current = newRun()
	p.idle = make(map[string]bool)
	for _, s := range all {
		if len(s.upstream) == 0 && !slices.Contains(steps, s) {
			for _, key := range s.nodes() {
				p.idle[key] = true
			}
		}
	}
	for _, s := range steps {
		if s.consume {
			s.intake.Store(newIntake(ctx, s))
		}
		for _, m := range s.meters {
			m.start(p.current)
		}
	}
	measure(steps, idle)
	err := p.net.Start(ctx)
	measure(all, off)
	settleAll(steps)
	if late := p.current.err(); late != nil {
		return late
	}
	if err != nil {
		return err
	}
	for _, s := range steps {
		if s.complete != nil {
			s.complete()
		}
	}
	return nil
}

// measure sets what all nodes are doing now.
func measure(steps []*step, a activity) {
	for _, s := range steps {
		for _, m := range s.meters {
			m.set(a)
		}
	}
}

// Stop ends the current run. By default, items in progress are dropped, use [glow.StopGracetime] to finish them.
// See [glow.Network.Stop] for details.
func (p *Pipeline) Stop() error {
	return p.net.Stop()
}

// Uptime returns how long the current run has taken so far, or how long the last one took.
func (p *Pipeline) Uptime() time.Duration {
	return p.net.Uptime()
}

// Draw saves the pipeline to a file in the DOT format of Graphviz. No steps can be added after that.
func (p *Pipeline) Draw(name string) error {
	if _, err := p.build(); err != nil {
		return err
	}
	return p.net.Draw(name)
}

// Links returns the links between the nodes of the pipeline, with one node for each replica.
// There are none until the pipeline is run or drawn. Use [Pipeline.Stats] for metrics of the steps.
func (p *Pipeline) Links() []*glow.Link {
	return p.net.Links()
}

// Edge connects two steps of a pipeline, see [Pipeline.Edges].
type Edge struct {
	From, To string // keys of the steps
	Failed   bool   // it carries the items that were set aside, for example by [TryMap]
	Queue    bool   // the items go through the queue of a [Through]
}

// Edges returns how the steps are connected, for example to draw them together with [Pipeline.Stats].
// It is safe to call at any time.
func (p *Pipeline) Edges() []Edge {
	p.mu.Lock()
	defer p.mu.Unlock()

	var all []Edge
	for _, s := range p.steps {
		if s.part {
			continue
		}
		if s.behind != nil {
			all = append(all, Edge{From: s.behind.key, To: s.key, Queue: true})
		}
		for _, up := range s.upstream {
			e := Edge{From: up.key, To: s.key}
			if up.part {
				e.From, e.Failed = up.upstream[0].key, up.optional
			}
			if !slices.Contains(all, e) { // Merge can get a stream more than once
				all = append(all, e)
			}
		}
	}
	return all
}

// append adds a step that reads from the upstream steps.
func (p *Pipeline) append(kind string, s *step, opt []StepOpt, upstream ...*step) *step {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.count++
	s.key = fmt.Sprintf("step%d-%s", p.count, kind)
	s.replicas = 1
	for _, o := range opt {
		o(s)
	}
	if s.replicas < 1 {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: the number of Replicas must be positive", s.key, ErrBadOption))
	}
	if s.bufferSet && (s.buffer < 0 || len(upstream) == 0) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: the number of Buffer must not be negative, and it is only for steps with input", s.key, ErrBadOption))
	}
	if s.headersSet && (!s.publishes || s.headers == nil) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: Headers needs a function, and is only for Through", s.key, ErrBadOption))
	}
	if s.partitioned && !s.publishes {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: PartitionBy is only for Through", s.key, ErrBadOption))
	}
	if s.partSet && (s.partName == "" || len(upstream) > 0 && !s.publishes) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: Part needs a name, and is only for Read, Consume and Through", s.key, ErrBadOption))
	}
	if s.ackTimeoutSet && (!s.consume && !s.publishes || s.ackTimeout <= 0) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: AckTimeout must be positive, and is only for Consume and Through", s.key, ErrBadOption))
	}
	if s.uncounted && !s.redeliver {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: Uncounted is only for Redeliver", s.key, ErrBadOption))
	}
	if s.inFlightSet && (!s.consume && !s.publishes || s.inFlight < 1) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: MaxInFlight must be positive, and is only for Consume and Through", s.key, ErrBadOption))
	}
	if s.retry && !s.callable {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: Retry is not for this kind of step", s.key, ErrBadOption))
	}
	if s.retries < 0 {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: the number of Retry must not be negative", s.key, ErrBadOption))
	}
	if s.maxOpenSet && (!s.keyed || s.maxOpen < 1) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: MaxOpen must be positive, and is only for BatchBy", s.key, ErrBadOption))
	}
	for _, l := range s.limiters {
		if !s.callable || l == nil {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: RateLimiter needs a limiter, and is not for every kind of step", s.key, ErrBadOption))
		}
	}
	for _, l := range s.limits {
		if !s.callable {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: Rate is not for this kind of step", s.key, ErrBadOption))
		}
		if l.n < 1 || l.per <= 0 {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: the number and the period of Rate must be positive", s.key, ErrBadOption))
		}
	}
	return p.connect(s, upstream)
}

// reject makes Run return an error for the step.
func (p *Pipeline) reject(s *step, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.errs = append(p.errs, fmt.Errorf("%s: %w", s.key, err))
}

// appendPart adds a step that is a part of another one.
func (p *Pipeline) appendPart(name string, s *step, of *step) *step {
	p.mu.Lock()
	defer p.mu.Unlock()

	s.key = of.key + "-" + name
	s.replicas = 1
	s.part = true
	return p.connect(s, []*step{of})
}

func (p *Pipeline) connect(s *step, upstream []*step) *step {
	if p.built {
		p.errs = append(p.errs, fmt.Errorf("%s: %w", s.key, ErrAlreadyBuilt))
	}
	s.upstream = upstream
	for _, up := range upstream {
		up.consumers++
	}
	p.steps = append(p.steps, s)
	return s
}

// build creates the nodes and links on the first call.
func (p *Pipeline) build() ([]*step, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.built {
		return p.steps, errors.Join(p.errs...)
	}
	p.built = true

	for _, s := range p.steps {
		if !s.terminal && s.consumers == 0 {
			p.errs = append(p.errs, fmt.Errorf("%s: %w", s.key, ErrUnusedStream))
		}
	}
	p.checkTracking()
	p.findParts()
	if len(p.errs) > 0 {
		return nil, errors.Join(p.errs...)
	}

	// Steps are always added after their upstream steps, but the upstream step has to know
	// if its data is shared between replicas.
	distributors := make(map[*step]bool)
	for _, s := range p.steps {
		for _, up := range s.upstream {
			if s.replicas > 1 && up.consumers == 1 {
				distributors[up] = true
			}
		}
	}

	check := func(key string, err error) {
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	for _, s := range p.steps {
		var opts []glow.NodeOpt
		if distributors[s] {
			opts = append(opts, glow.Distributor())
		}
		for _, key := range s.nodes() {
			var m *meter
			if !s.part {
				m = &meter{step: s}
				s.meters = append(s.meters, m)
			}
			check(key, s.add(key, m, opts...))
		}
	}
	if len(p.errs) > 0 {
		return nil, errors.Join(p.errs...)
	}

	// add prepares a node to be linked. If it shares its data between the receivers, each item goes to only one of them.
	shares := make(map[string]bool)
	add := func(key, makes string, shared, tracked bool) {
		shares[key] = shared
		if tracked {
			p.hops[key] = &hop{makes: makes}
		}
	}
	link := func(from, to string, opt ...glow.LinkOpt) {
		check(to, p.net.AddLink(from, to, opt...))
		if h, ok := p.hops[from]; ok && (h.fan == 0 || !shares[from]) {
			h.fan++
		}
	}
	for _, s := range p.steps {
		for _, key := range s.nodes() {
			add(key, s.makes, distributors[s], s.tracked)
		}
		var inputs []string // nodes that send data to this step
		for i, up := range s.upstream {
			from := up.nodes()
			if slices.Contains(s.upstream[:i], up) {
				// Merge has got the same stream more than once. Two nodes can have only one link,
				// so one more node is needed to send the data again.
				again := fmt.Sprintf("%s-again%d", s.key, i)
				_, err := p.net.AddNode(glow.Key(again), glow.EmitFunc(forward))
				check(again, err)
				add(again, "", false, up.tracked)
				for _, key := range from {
					link(key, again)
				}
				from = []string{again}
			}
			if s.replicas > 1 && up.consumers > 1 {
				// Upstream step sends all of its data to every consumer,
				// so one more node is needed to share it between the replicas.
				share := s.key + "-share"
				_, err := p.net.AddNode(glow.Key(share), glow.Distributor(), glow.EmitFunc(forward))
				check(share, err)
				add(share, "", true, up.tracked)
				for _, key := range from {
					link(key, share)
				}
				from = []string{share}
			}
			inputs = append(inputs, from...)
		}
		for _, x := range inputs {
			for _, y := range s.nodes() {
				size := (s.buffer + len(inputs) - 1) / len(inputs)
				link(x, y, glow.Size(size))
			}
		}
	}
	return p.steps, errors.Join(p.errs...)
}

// nodes returns the keys of the nodes of the step.
func (s *step) nodes() []string {
	if s.replicas == 1 {
		return []string{s.key}
	}
	keys := make([]string, s.replicas)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s-r%d", s.key, i+1)
	}
	return keys
}

func forward(_ context.Context, in any, emit func(any)) error {
	emit(in)
	return nil
}
