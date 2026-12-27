package main

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow"
)

// metrics counts calls of the node functions and the time spent in them.
// A real service would use its metrics library here in the same way.
type metrics struct {
	mu    sync.Mutex
	nodes map[string]*nodeMetrics
}

type nodeMetrics struct {
	calls int
	time  time.Duration
}

func newMetrics() *metrics {
	return &metrics{nodes: make(map[string]*nodeMetrics)}
}

func (m *metrics) middleware(node string, next glow.NodeFunc) glow.NodeFunc {
	return func(ctx context.Context, data any, emit func(any)) error {
		begin := time.Now()
		err := next(ctx, data, emit)

		m.mu.Lock()
		defer m.mu.Unlock()
		n := m.nodes[node]
		if n == nil {
			n = &nodeMetrics{}
			m.nodes[node] = n
		}
		n.calls++
		n.time += time.Since(begin)
		return err
	}
}

func (m *metrics) log(l *slog.Logger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, node := range slices.Sorted(maps.Keys(m.nodes)) {
		n := m.nodes[node]
		l.Info("node", "key", node, "calls", n.calls, "time", n.time.Round(time.Microsecond))
	}
}
