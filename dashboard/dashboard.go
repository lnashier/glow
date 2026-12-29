// Package dashboard has a web page that shows a pipeline while it runs: how the steps are connected, how fast they are, what
// fails, and which step slows down the others. A [Monitor] does the same for a network that is not a pipeline.
//
//	mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("orders", p)))
//
// The path has to end with a slash. The page needs nothing from the internet, and never shows the data of the items.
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
	Kind    string  `json:"kind"` // pipeline or network
	Problem string  `json:"problem,omitempty"`
	Failure *failed `json:"failure,omitempty"`
	Links   []link  `json:"links,omitempty"`

	Name   string  `json:"name"`
	Now    float64 `json:"now"` // grows steadily, for the rates
	Uptime float64 `json:"uptime"`
	Steps  []step  `json:"steps"`
	Edges  []edge  `json:"edges"`
}

// link leads to another page.
type link struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// failed tells which node of a network has failed. The text of the error could contain data, so it is left out.
type failed struct {
	Node string  `json:"node"`
	Ago  float64 `json:"ago"`
}

// step is a step of a pipeline, or a node of a network.
type step struct {
	Key           string  `json:"key"`
	Replicas      int     `json:"replicas"`
	In            int     `json:"in"`
	Out           int     `json:"out"`
	Retries       int     `json:"retries"`
	Failed        int     `json:"failed"`
	AckFailed     int     `json:"ackFailed"`
	Lost          int     `json:"lost"`
	LimiterFailed int     `json:"limiterFailed"`
	Late          int     `json:"late"`
	Idle          float64 `json:"idle"`
	Busy          float64 `json:"busy"`
	Waiting       float64 `json:"waiting"`
	Blocked       float64 `json:"blocked"`
	InFlight      int     `json:"inFlight"`
	Oldest        float64 `json:"oldest"`

	// These are only for nodes
	Lanes       []lanes `json:"lanes,omitempty"`
	Distributor bool    `json:"distributor,omitempty"`
	Stream      bool    `json:"stream,omitempty"` // its times are not known
	State       string  `json:"state,omitempty"`  // left, failed, done or unused
}

// lanes has the numbers of a node for the items of one link.
type lanes struct {
	From    string  `json:"from"`
	In      int     `json:"in"`
	Idle    float64 `json:"idle"`
	Busy    float64 `json:"busy"`
	Blocked float64 `json:"blocked"`
}

type edge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Failed bool   `json:"failed,omitempty"`
	Queue  bool   `json:"queue,omitempty"`

	// These are only for the links of a network
	Items  int  `json:"items,omitempty"`
	Paused bool `json:"paused,omitempty"`
}

// Handler returns the page of a pipeline. The name is its title. Each process shows only what it does itself, so when several of
// them share the work, each one has a page of its own. Use [Link] to get from one to the next.
func Handler(name string, p *pipe.Pipeline, opt ...Option) http.Handler {
	return handler(func(now time.Duration) stats { return read(name, p, now) }, opt)
}

// Option configures a page.
type Option func(*page)

// page is what the options change.
type page struct {
	links []link
}

// Link adds a link to another page at the top, for example to the one of another process. Give every page the same links: the one
// that leads to the page itself is shown as the current one. The URL can be relative.
func Link(name, url string) Option {
	return func(p *page) {
		p.links = append(p.links, link{name, url})
	}
}

// handler serves the page, which gets its numbers from read.
func handler(read func(now time.Duration) stats, opt []Option) http.Handler {
	var p page
	for _, o := range opt {
		o(&p)
	}
	start := time.Now()
	mux := http.NewServeMux()
	for path, file := range map[string]string{
		"GET /{$}":           "assets/index.html",
		"GET /dashboard.css": "assets/dashboard.css",
		"GET /dashboard.js":  "assets/dashboard.js",
		"GET /layout.js":     "assets/layout.js",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFileFS(w, r, assets, file)
		})
	}
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		all := read(time.Since(start))
		all.Links = p.links
		_ = json.NewEncoder(w).Encode(all)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the files above, so that nothing else could run on the page
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func read(name string, p *pipe.Pipeline, now time.Duration) stats {
	all := stats{Kind: "pipeline", Name: name, Now: now.Seconds(), Uptime: p.Uptime().Seconds(), Steps: []step{}, Edges: []edge{}}
	for _, s := range p.Stats() {
		all.Steps = append(all.Steps, step{
			Key: s.Step, Replicas: s.Replicas, In: s.In, Out: s.Out, Retries: s.Retries, Failed: s.Failed,
			AckFailed: s.AckFailed, Lost: s.Lost, LimiterFailed: s.LimiterFailed, Late: s.Late,
			Idle: s.Idle.Seconds(), Busy: s.Busy.Seconds(), Waiting: s.Waiting.Seconds(), Blocked: s.Blocked.Seconds(),
			InFlight: s.InFlight, Oldest: s.Oldest.Seconds(),
		})
	}
	for _, e := range p.Edges() {
		all.Edges = append(all.Edges, edge{From: e.From, To: e.To, Failed: e.Failed, Queue: e.Queue})
	}
	return all
}
