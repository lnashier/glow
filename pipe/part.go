package pipe

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ErrBadPart is returned when [Part] is used with a step that doesn't start a part, when a part has more than one name, and when
// [Pipeline.RunParts] is told to run a part that doesn't exist.
var ErrBadPart = errors.New("bad part")

// Part names the part of the pipeline that starts with the step, for [Pipeline.RunParts].
//
// [Through] cuts a pipeline into parts. A part is everything that is still connected. It starts with [Read], [Consume] or Through,
// and these are the steps that Part works with. For Through, it names the part that receives from the queue, as the step that
// publishes belongs to the part before it. If a part starts with several steps, because their streams are merged later, one name
// is enough. Parts with the same name run together.
func Part(name string) StepOpt {
	return func(s *step) {
		s.partSet = true
		s.partName = name
	}
}

// RunParts is like [Pipeline.Run], but runs only the parts with these names, see [Part]. The others run in other processes that
// build the same pipeline. All parts must have a name, so that none is forgotten.
//
// The queues between parts that run in different processes must be shared by them. Glow can't check that.
//
// A part that starts with [Read] should run in one process only, because each one reads the whole input. A part that starts
// with [Consume] or [Through] can run in any number of them.
//
// [Stream.Collect] and [Stream.Count] have no result if their part doesn't run, see [Result.Get].
func (p *Pipeline) RunParts(ctx context.Context, names ...string) error {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	all, err := p.build()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("%w: no name", ErrBadPart)
	}
	known := make(map[string]bool)
	var steps []*step
	for _, s := range all {
		name := p.parts[s]
		if name == "" {
			return fmt.Errorf("%s: %w: its part has no name", s.key, ErrBadPart)
		}
		known[name] = true
		if slices.Contains(names, name) {
			steps = append(steps, s)
		}
	}
	for _, name := range names {
		if !known[name] {
			return fmt.Errorf("%w: there is no part %q", ErrBadPart, name)
		}
	}
	return p.run(ctx, all, steps)
}

// findParts finds out which steps are connected, and gives them the name of their part.
func (p *Pipeline) findParts() {
	parent := make(map[*step]*step, len(p.steps))
	find := func(s *step) *step {
		for parent[s] != s {
			s = parent[s]
		}
		return s
	}
	for _, s := range p.steps {
		parent[s] = s
		for _, up := range s.upstream {
			parent[find(up)] = s
		}
	}
	names := make(map[*step]string)
	for _, s := range p.steps {
		// The first step of Through only keeps the name for the part after it
		if !s.partSet || s.publishes {
			continue
		}
		root := find(s)
		if name, ok := names[root]; ok && name != s.partName {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: it is called %q and %q", s.key, ErrBadPart, name, s.partName))
		}
		names[root] = s.partName
	}
	p.parts = make(map[*step]string, len(p.steps))
	for _, s := range p.steps {
		p.parts[s] = names[find(s)]
	}
}
