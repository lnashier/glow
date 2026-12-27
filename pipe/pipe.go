// Package pipe builds type-safe pipelines on top of [glow.Network].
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
// A [Stream] can be used more than once, every step using it receives all the data. [Merge] joins streams.
//
// The function of a step is called for one data point at a time, unless the step has [Replicas].
//
// An error returned by a step ends the run. See [Retry] to try again, and [TryMap] to go on without the data
// that can't be processed.
//
// Data stays in order as long as it doesn't go through a step with replicas or [Merge].
package pipe

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/help"
	"github.com/lnashier/glow/typed"
)

var (
	// ErrUnusedStream is returned when the data of a step goes nowhere.
	ErrUnusedStream = errors.New("stream is not used")
	// ErrBadReplicas is returned when the number of replicas is less than one.
	ErrBadReplicas = errors.New("replicas must be positive")
	// ErrOtherPipeline is returned when streams of different pipelines are merged.
	ErrOtherPipeline = errors.New("stream belongs to another pipeline")
	// ErrAlreadyBuilt is returned when a step is added after the Pipeline was run or drawn.
	ErrAlreadyBuilt = errors.New("pipeline is already built")
)

// Emit sends data to the next steps.
// It returns false when the step is told to stop, no more data should be emitted after that.
type Emit[T any] = typed.Emit[T]

// Pipeline is a set of connected steps. Steps should be added from a single goroutine.
type Pipeline struct {
	net   *glow.Network
	runMu sync.Mutex // allows one run at a time

	mu    sync.Mutex // guards the fields below
	steps []*step
	count int // number of steps added by the user
	built bool
	errs  []error
}

// step is a part of the Pipeline, made of one Node for each replica.
type step struct {
	key       string
	replicas  int
	upstream  []*step
	consumers int  // number of steps using the data of this step
	terminal  bool // set if the step doesn't send data

	callable bool // set if the step supports options about the calls of its function: Retry and Rate
	retry    bool // set if retries are requested
	retries  int
	delay    func(retry int) time.Duration
	limits   []*limiter

	keyed      bool // set if the step makes batches by key
	maxOpenSet bool
	maxOpen    int

	part   bool     // set if the step is a part of another one
	meters []*meter // one for each replica

	// add adds a Node for one replica. The meter is nil if the step is a part of another one.
	add func(key string, m *meter, opt ...glow.NodeOpt) error
	// begin and complete are called before a run, and after a complete run
	begin    func()
	complete func()
}

// StepOpt configures a step.
type StepOpt func(*step)

// Key sets the key of the step, it is used in errors and drawings. By default, it is made of the step number and kind.
func Key(k string) StepOpt {
	return func(s *step) {
		s.key = k
	}
}

// Replicas sets how many data points the step can process at the same time. Data is shared between the replicas,
// so every data point is still processed once. The function of the step must be safe for concurrent use.
func Replicas(n int) StepOpt {
	return func(s *step) {
		s.replicas = n
	}
}

// New creates an empty Pipeline.
func New(opt ...glow.NetworkOpt) *Pipeline {
	return &Pipeline{net: glow.New(opt...)}
}

// Run runs the Pipeline and waits for it to finish. Every run starts fresh.
//
// Mistakes made while adding steps are returned here, and nothing is run. See [glow.Network.Start] for other errors.
// Results are available only when Run returns nil. They are partial if the Pipeline is ended by [Pipeline.Stop].
func (p *Pipeline) Run(ctx context.Context) error {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	steps, err := p.build()
	if err != nil {
		return err
	}
	for _, s := range steps {
		if s.begin != nil {
			s.begin()
		}
	}
	measure(steps, idle)
	err = p.net.Start(ctx)
	measure(steps, off)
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

// measure tells all the nodes what they are doing now.
func measure(steps []*step, a activity) {
	for _, s := range steps {
		for _, m := range s.meters {
			m.set(a)
		}
	}
}

// Stop ends the current run. See [glow.Network.Stop].
func (p *Pipeline) Stop() error {
	return p.net.Stop()
}

// Uptime returns how long the Pipeline has been running, or ran the last time.
func (p *Pipeline) Uptime() time.Duration {
	return p.net.Uptime()
}

// Draw saves a DOT description of the Pipeline to the specified path.
func (p *Pipeline) Draw(name string) error {
	if _, err := p.build(); err != nil {
		return err
	}
	return help.Draw(p.net, name)
}

// Links returns the links between the nodes of the Pipeline, for example to report how much data has passed.
// A step has a Node for each replica. There are no links until the Pipeline is run or drawn.
func (p *Pipeline) Links() []*glow.Link {
	return p.net.Links()
}

// append adds a step reading from the upstream steps.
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
		p.errs = append(p.errs, fmt.Errorf("%s: %w", s.key, ErrBadReplicas))
	}
	if s.retry && !s.callable {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: not supported by the step", s.key, ErrBadRetry))
	}
	if s.retries < 0 {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: negative number", s.key, ErrBadRetry))
	}
	if s.maxOpenSet && (!s.keyed || s.maxOpen < 1) {
		p.errs = append(p.errs, fmt.Errorf("%s: %w: MaxOpen must be positive, and is only for BatchBy", s.key, ErrBadBatch))
	}
	for _, l := range s.limits {
		if !s.callable {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: not supported by the step", s.key, ErrBadRate))
		}
		if l.n < 1 || l.per <= 0 {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: number and period must be positive", s.key, ErrBadRate))
		}
	}
	return p.connect(s, upstream)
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

// build makes the Network, only once.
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
				m = &meter{}
				s.meters = append(s.meters, m)
			}
			check(key, s.add(key, m, opts...))
		}
	}
	if len(p.errs) > 0 {
		return nil, errors.Join(p.errs...)
	}

	for _, s := range p.steps {
		for _, up := range s.upstream {
			from := up.nodes()
			if s.replicas > 1 && up.consumers > 1 {
				// Upstream step sends all of its data to every consumer,
				// so one more Node is needed to share it between the replicas.
				share := s.key + "-share"
				_, err := p.net.AddNode(glow.Key(share), glow.Distributor(), glow.EmitFunc(forward))
				check(share, err)
				for _, key := range from {
					check(share, p.net.AddLink(key, share))
				}
				from = []string{share}
			}
			for _, x := range from {
				for _, y := range s.nodes() {
					check(y, p.net.AddLink(x, y))
				}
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
