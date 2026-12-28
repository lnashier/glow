// Package dashboard has a web page that shows a pipeline while it runs: how the steps are connected, how fast they are, what
// fails, and which step slows down the others.
//
//	mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("orders", p)))
//
// The path has to end with a slash. The page needs nothing from the internet, and shows what [pipe.Pipeline.Stats] and
// [pipe.Pipeline.Edges] return, never the data of the items.
//
// There is no access control. Anyone who can open the page sees the names and the numbers of the steps, so serve it on an
// internal address, or put your own check in front of it. The page can't change anything.
package dashboard

import (
	"embed"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lnashier/glow/pipe"
)

//go:embed assets
var assets embed.FS

// stats is what the page asks for again and again. Times are in seconds.
type stats struct {
	Name   string  `json:"name"`
	Now    float64 `json:"now"` // grows steadily, for the rates
	Uptime float64 `json:"uptime"`
	Steps  []step  `json:"steps"`
	Edges  []edge  `json:"edges"`
}

type step struct {
	Key           string  `json:"key"`
	Replicas      int     `json:"replicas"`
	In            int     `json:"in"`
	Out           int     `json:"out"`
	Retries       int     `json:"retries"`
	Failed        int     `json:"failed"`
	AckFailed     int     `json:"ackFailed"`
	LimiterFailed int     `json:"limiterFailed"`
	Late          int     `json:"late"`
	Idle          float64 `json:"idle"`
	Busy          float64 `json:"busy"`
	Waiting       float64 `json:"waiting"`
	Blocked       float64 `json:"blocked"`
	InFlight      int     `json:"inFlight"`
	Oldest        float64 `json:"oldest"`
}

type edge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Failed bool   `json:"failed,omitempty"`
	Queue  bool   `json:"queue,omitempty"`
}

// Handler returns the page of a pipeline. The name is its title. Each process shows only what it does itself, so when several of
// them share the work, each one has a page of its own.
func Handler(name string, p *pipe.Pipeline) http.Handler {
	start := time.Now()
	mux := http.NewServeMux()
	for path, file := range map[string]string{
		"GET /{$}":           "assets/index.html",
		"GET /dashboard.css": "assets/dashboard.css",
		"GET /dashboard.js":  "assets/dashboard.js",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFileFS(w, r, assets, file)
		})
	}
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(read(name, p, time.Since(start)))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the files above, so that nothing else could run on the page
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func read(name string, p *pipe.Pipeline, now time.Duration) stats {
	all := stats{Name: name, Now: now.Seconds(), Uptime: p.Uptime().Seconds(), Steps: []step{}, Edges: []edge{}}
	for _, s := range p.Stats() {
		all.Steps = append(all.Steps, step{
			Key: s.Step, Replicas: s.Replicas, In: s.In, Out: s.Out, Retries: s.Retries, Failed: s.Failed,
			AckFailed: s.AckFailed, LimiterFailed: s.LimiterFailed, Late: s.Late,
			Idle: s.Idle.Seconds(), Busy: s.Busy.Seconds(), Waiting: s.Waiting.Seconds(), Blocked: s.Blocked.Seconds(),
			InFlight: s.InFlight, Oldest: s.Oldest.Seconds(),
		})
	}
	for _, e := range p.Edges() {
		all.Edges = append(all.Edges, edge(e))
	}
	return all
}
