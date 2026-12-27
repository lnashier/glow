package flow

import (
	"context"
	"fmt"
	"github.com/lnashier/glow"
	"github.com/lnashier/glow/help"
	"slices"
	"sync"
	"time"
)

type Plan struct {
	net       *glow.Network
	once      *sync.Once
	opts      []*stepOpts
	resets    []func()
	callbacks []func()
	runMu     sync.Mutex // allows one run at a time

	errMu   sync.Mutex // guards the errors below
	err     error      // error of building the Plan, the Plan can't run
	runErr  error      // error of the last run
	drawErr error      // errors of drawing the Plan, the Plan can still run
}

func New(opt ...glow.NetworkOpt) *Plan {
	return &Plan{
		net:  glow.New(opt...),
		once: &sync.Once{},
	}
}

func (p *Plan) Step(opt ...StepOpt) *Plan {
	p.opts = append(p.opts, (&stepOpts{}).apply(opt...))
	return p
}

// Run runs the Plan and waits for it to finish. Every run starts fresh.
// Results are reported only if the run is complete or ended by Stop.
func (p *Plan) Run(ctx context.Context) *Plan {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	p.build()
	if p.buildError() != nil {
		return p
	}

	p.setRunError(nil)
	for _, reset := range p.resets {
		reset()
	}
	if err := p.net.Start(ctx); err != nil {
		p.setRunError(err)
		return p
	}
	for _, callback := range p.callbacks {
		callback()
	}
	return p
}

// Stop ends the current run. See glow.Network.Stop.
func (p *Plan) Stop() *Plan {
	p.appendError(p.net.Stop())
	return p
}

// Draw saves a DOT description of the Plan to the specified path.
// The Plan can still run if drawing fails, the error is available from Error.
func (p *Plan) Draw(name string) *Plan {
	p.build()
	err := help.Draw(p.net, name)

	p.errMu.Lock()
	defer p.errMu.Unlock()
	p.drawErr = joinErrors(p.drawErr, err)
	return p
}

func (p *Plan) Uptime(uf func(d time.Duration)) *Plan {
	uf(p.net.Uptime())
	return p
}

// Error retrieves any error that occurred during the building, drawing and the last execution of the pipeline.
func (p *Plan) Error() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return joinErrors(joinErrors(p.err, p.runErr), p.drawErr)
}

func (p *Plan) buildError() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.err
}

func (p *Plan) setRunError(err error) {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	p.runErr = err
}

func (p *Plan) build() {
	p.once.Do(func() {
		replicaKeygen := func(key string, r int) string {
			return fmt.Sprintf("%s-r%d", key, r)
		}

		steps := make(map[string][]*Step)

		// make nodes
		for _, opts := range p.opts {
			if opts.replicas < 1 {
				opts.replicas = 1
			}

			if slices.Contains(linearKinds, opts.kind) && opts.replicas != 1 {
				p.appendError(fmt.Errorf("%s step concurrency != 1", opts.kind))
			}

			var replicas []*Step

			for i := range opts.replicas {
				replicaKey := opts.key
				if opts.replicas > 1 && len(opts.key) > 0 {
					replicaKey = replicaKeygen(opts.key, i+1)
				}
				nodeOpts := []glow.NodeOpt{
					glow.Key(replicaKey),
					glow.EmitFunc(opts.sf),
				}
				if opts.distributor {
					nodeOpts = append(nodeOpts, glow.Distributor())
				}
				nodeID, err := p.net.AddNode(nodeOpts...)
				p.appendError(err)
				if err == nil {
					replicas = append(replicas, &Step{
						id:   nodeID,
						kind: opts.kind,
					})
				}
			}

			steps[opts.key] = replicas

			if opts.reset != nil {
				p.resets = append(p.resets, opts.reset)
			}
			if opts.callback != nil {
				p.callbacks = append(p.callbacks, opts.callback)
			}
		}

		// make links
		for _, y := range p.opts {
			for _, yReplica := range steps[y.key] {
				for _, x := range y.connections {
					xReplicas := steps[x]
					if len(xReplicas) < 1 {
						p.appendError(fmt.Errorf("%s connecting to unknown %s", y.key, x))
						continue
					}
					for _, xReplica := range xReplicas {
						p.appendError(p.net.AddLink(xReplica.id, yReplica.id))
					}
				}
			}
		}
	})
}

func (p *Plan) appendError(err error) {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	p.err = joinErrors(p.err, err)
}

func joinErrors(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return fmt.Errorf("%w %w", a, b)
	}
}
