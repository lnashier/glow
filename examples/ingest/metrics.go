package main

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/lnashier/glow/pipe"
)

// serve starts a server with metrics in the text format of Prometheus.
func serve(addr string, p *pipe.Pipeline) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		stats := p.Stats()
		for _, m := range []struct {
			name  string
			value func(pipe.StepStats) any
		}{
			{"received", func(s pipe.StepStats) any { return s.In }},
			{"emitted", func(s pipe.StepStats) any { return s.Out }},
			{"retries", func(s pipe.StepStats) any { return s.Retries }},
			{"failed", func(s pipe.StepStats) any { return s.Failed }},
			{"late", func(s pipe.StepStats) any { return s.Late }},
			{"idle_seconds", func(s pipe.StepStats) any { return s.Idle.Seconds() }},
			{"busy_seconds", func(s pipe.StepStats) any { return s.Busy.Seconds() }},
			{"waiting_seconds", func(s pipe.StepStats) any { return s.Waiting.Seconds() }},
			{"blocked_seconds", func(s pipe.StepStats) any { return s.Blocked.Seconds() }},
		} {
			fmt.Fprintf(w, "# TYPE ingest_step_%s_total counter\n", m.name)
			for _, s := range stats {
				fmt.Fprintf(w, "ingest_step_%s_total{step=%q} %v\n", m.name, s.Step, m.value(s))
			}
		}
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	server := &http.Server{Addr: l.Addr().String(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(l) }()
	return server, nil
}

// percent returns the part of the time of the step.
func percent(s pipe.StepStats, d time.Duration) string {
	total := s.Idle + s.Busy + s.Waiting + s.Blocked
	if total == 0 {
		return "0%"
	}
	return fmt.Sprintf("%d%%", 100*d/total)
}
