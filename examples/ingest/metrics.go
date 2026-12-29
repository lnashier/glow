package main

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/pipe"
)

// serve starts a server with a page that shows the pipeline, and metrics in the text format of Prometheus.
func serve(addr string, p *pipe.Pipeline) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("ingest", p)))
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		stats := p.Stats()
		for _, m := range []struct {
			name  string
			kind  string
			value func(pipe.StepStats) any
		}{
			{"received_total", "counter", func(s pipe.StepStats) any { return s.In }},
			{"emitted_total", "counter", func(s pipe.StepStats) any { return s.Out }},
			{"retries_total", "counter", func(s pipe.StepStats) any { return s.Retries }},
			{"failed_total", "counter", func(s pipe.StepStats) any { return s.Failed }},
			{"late_total", "counter", func(s pipe.StepStats) any { return s.Late }},
			{"idle_seconds_total", "counter", func(s pipe.StepStats) any { return s.Idle.Seconds() }},
			{"busy_seconds_total", "counter", func(s pipe.StepStats) any { return s.Busy.Seconds() }},
			{"waiting_seconds_total", "counter", func(s pipe.StepStats) any { return s.Waiting.Seconds() }},
			{"blocked_seconds_total", "counter", func(s pipe.StepStats) any { return s.Blocked.Seconds() }},
			{"ack_failed_total", "counter", func(s pipe.StepStats) any { return s.AckFailed }},
			{"lost_total", "counter", func(s pipe.StepStats) any { return s.Lost }},
			// An age that keeps growing means that an event is stuck
			{"in_flight", "gauge", func(s pipe.StepStats) any { return s.InFlight }},
			{"oldest_seconds", "gauge", func(s pipe.StepStats) any { return s.Oldest.Seconds() }},
		} {
			fmt.Fprintf(w, "# TYPE ingest_step_%s %s\n", m.name, m.kind)
			for _, s := range stats {
				fmt.Fprintf(w, "ingest_step_%s{step=%q} %v\n", m.name, s.Step, m.value(s))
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
