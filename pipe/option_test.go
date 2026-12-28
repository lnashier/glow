package pipe_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// All mistakes share one error, so the text has to tell what is wrong.
func TestBadOptions(t *testing.T) {
	read := func(p *pipe.Pipeline, opt ...pipe.StepOpt) pipe.Stream[int] {
		return pipe.Read(p, numbers(1), append(opt, pipe.Key("read"))...)
	}
	capture := func(opt ...pipe.StepOpt) func(*pipe.Pipeline) {
		return func(p *pipe.Pipeline) { read(p).Capture(ignore, append(opt, pipe.Key("x"))...) }
	}
	filter := func(opt pipe.StepOpt) func(*pipe.Pipeline) {
		return func(p *pipe.Pipeline) { read(p).Filter(isEven, opt, pipe.Key("x")).Capture(ignore) }
	}
	through := func(q pipe.Queue, codec pipe.Codec[int], opt ...pipe.StepOpt) func(*pipe.Pipeline) {
		return func(p *pipe.Pipeline) {
			s, bad := pipe.Through(read(p), q, codec, append(opt, pipe.Key("x"))...)
			bad.Capture(ignore)
			s.Capture(ignore)
		}
	}
	json := pipe.JSON[int]()
	for _, tc := range []struct {
		build func(*pipe.Pipeline)
		want  string
	}{
		{capture(pipe.Replicas(0)), "x: bad option: the number of Replicas must be positive"},
		{capture(pipe.Buffer(-1)), "x: bad option: the number of Buffer must not be negative, and it is only for steps with input"},
		{capture(pipe.Retry(-1, nil)), "x: bad option: the number of Retry must not be negative"},
		{filter(pipe.Retry(1, nil)), "x: bad option: Retry is not for this kind of step"},
		{capture(pipe.Rate(0, time.Second)), "x: bad option: the number and the period of Rate must be positive"},
		{filter(pipe.Rate(1, time.Second)), "x: bad option: Rate is not for this kind of step"},
		{capture(pipe.RateLimiter(nil)), "x: bad option: RateLimiter needs a limiter, and is not for every kind of step"},
		{capture(pipe.MaxOpen(1)), "x: bad option: MaxOpen must be positive, and is only for BatchBy"},
		{capture(pipe.MaxInFlight(1)), "x: bad option: MaxInFlight must be positive, and is only for Consume and Through"},
		{capture(pipe.AckTimeout(1)), "x: bad option: AckTimeout must be positive, and is only for Consume and Through"},
		{capture(pipe.Uncounted()), "x: bad option: Uncounted is only for Redeliver"},
		{capture(pipe.Headers(nil)), "x: bad option: Headers needs a function, and is only for Through"},
		{capture(pipe.PartitionBy(parity)), "x: bad option: PartitionBy is only for Through"},
		{capture(pipe.Part("a")), "x: bad option: Part needs a name, and is only for Read, Consume and Through"},
		{func(p *pipe.Pipeline) { read(p).Take(-1, pipe.Key("x")).Capture(ignore) }, "x: bad option: the number of Take must not be negative"},
		{func(p *pipe.Pipeline) { pipe.Batch(read(p), 0, 0, pipe.Key("x")).Capture(ignore) }, "x: bad option: the size of a batch must be positive"},
		{func(p *pipe.Pipeline) { pipe.Batch(read(p), 1, -1, pipe.Key("x")).Capture(ignore) }, "x: bad option: the wait of a batch must not be negative"},
		{func(p *pipe.Pipeline) { read(p).Redeliver(nil, pipe.Key("x")) }, "x: bad option: Redeliver is not for items from Read"},
		{func(p *pipe.Pipeline) { pipe.Consume[int](p, nil, pipe.Key("x")).Capture(ignore) }, "x: bad option: a source is needed"},
		{func(p *pipe.Pipeline) {
			ok, bad := pipe.Decode[int](pipe.Consume(p, memqueue.New()), nil, pipe.Key("x"))
			ok.Capture(ignore)
			bad.Capture(ignore)
		}, "x: bad option: a codec is needed"},
		{through(nil, json), "x: bad option: a queue is needed"},
		{through(memqueue.New(), nil), "x: bad option: a codec is needed"},
		{through(memqueue.New(), pipe.Versions(json, "")), "x-decode: bad option: a name in Versions must not be empty"},
	} {
		p := pipe.New()
		tc.build(p)
		if err := p.Run(context.Background()); !errors.Is(err, pipe.ErrBadOption) || err.Error() != tc.want {
			t.Errorf("got  %v\nwant %s", err, tc.want)
		}
	}
}
