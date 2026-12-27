package glow_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lnashier/glow"
)

func observedNet(t *testing.T, opt ...glow.NetworkOpt) *glow.Network {
	t.Helper()
	net := glow.New(opt...)
	addNode(t, net, "seed", emitN(3))
	addNode(t, net, "mid", counter(&atomic.Int64{}))
	addNode(t, net, "last", counter(&atomic.Int64{}))
	addLink(t, net, "seed", "mid")
	addLink(t, net, "mid", "last")
	return net
}

func TestLogger(t *testing.T) {
	for _, tt := range []struct {
		level slog.Level
		want  []string
		not   []string
	}{
		{level: slog.LevelInfo, not: []string{"msg"}},
		{level: slog.LevelDebug, want: []string{`msg="node is up" node=mid role=transit`, `msg="network is down"`}, not: []string{"data="}},
		{level: glow.LevelData, want: []string{`msg="data sent" from=seed to=mid data=2`, `msg="data received" from=mid to=last data=0`}},
	} {
		var out bytes.Buffer
		start(t, observedNet(t, glow.Logger(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: tt.level})))))
		for _, want := range tt.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: %q is missing in\n%s", tt.level, want, out.String())
			}
		}
		for _, not := range tt.not {
			if strings.Contains(out.String(), not) {
				t.Errorf("%s: unexpected %q in\n%s", tt.level, not, out.String())
			}
		}
	}
	// no logger is the same as no logs
	start(t, observedNet(t, glow.Logger(nil)))
}

func TestMiddleware(t *testing.T) {
	type ctxKey struct{}
	var mu sync.Mutex
	calls, emitted := map[string]int{}, map[string]int{}
	var order []string
	metrics := func(node string, next glow.NodeFunc) glow.NodeFunc {
		return func(ctx context.Context, data any, emit func(any)) error {
			mu.Lock()
			calls[node]++
			order = append(order, "outer")
			mu.Unlock()
			return next(context.WithValue(ctx, ctxKey{}, node), data, func(out any) {
				mu.Lock()
				emitted[node]++
				mu.Unlock()
				emit(out)
			})
		}
	}
	inner := func(node string, next glow.NodeFunc) glow.NodeFunc {
		return func(ctx context.Context, data any, emit func(any)) error {
			mu.Lock()
			order = append(order, "inner")
			mu.Unlock()
			if got := ctx.Value(ctxKey{}); got != node {
				t.Errorf("context of %s has %v", node, got)
			}
			if (data == nil) != (node == "seed") {
				t.Errorf("%s called with %v", node, data)
			}
			return next(ctx, data, emit)
		}
	}
	net := observedNet(t, glow.Middleware(metrics, inner))
	for run := 1; run <= 2; run++ {
		start(t, net)
		for node, want := range map[string][2]int{"seed": {run, 3 * run}, "mid": {3 * run, 3 * run}, "last": {3 * run, 0}} {
			if calls[node] != want[0] || emitted[node] != want[1] {
				t.Errorf("run %d: %s called %d times and emitted %d, want %v", run, node, calls[node], emitted[node], want)
			}
		}
	}
	if order[0] != "outer" || !slices.Contains(order, "inner") {
		t.Errorf("order %v", order[:4])
	}
}

func TestMiddlewareError(t *testing.T) {
	errNode := errors.New("node failed")
	net := observedNet(t, glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
		if node != "last" {
			return next
		}
		return func(context.Context, any, func(any)) error { return errNode }
	}))
	if err := net.Start(context.Background()); !errors.Is(err, errNode) {
		t.Errorf("Start: %v, want %v", err, errNode)
	}
}

func TestLinkEnds(t *testing.T) {
	link, err := observedNet(t).Link("seed", "mid")
	if err != nil {
		t.Fatal(err)
	}
	if link.From() != "seed" || link.To() != "mid" {
		t.Errorf("link from %s to %s", link.From(), link.To())
	}
}
