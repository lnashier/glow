// Package browsertest opens the pages of package dashboard in a browser, and checks what they show.
//
// It is a module of its own, so that glow doesn't depend on what it needs. It uses Chrome or Chromium if one is installed, without a
// window and with an empty profile. If there is none, the tests are skipped, but not in CI.
package browsertest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/pipe"
)

var browser context.Context // nil if there is no browser

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	opt := chromedp.DefaultExecAllocatorOptions[:]
	if os.Getenv("CI") != "" {
		opt = append(opt, chromedp.NoSandbox) // the machines of GitHub don't allow the sandbox
	}
	alloc, cancel := chromedp.NewExecAllocator(context.Background(), opt...)
	defer cancel()
	ctx, cancel := chromedp.NewContext(alloc)
	defer cancel()
	if err := chromedp.Do(ctx); err == nil {
		browser = ctx
	} else if os.Getenv("CI") != "" {
		fmt.Println("no browser:", err)
		return 1
	}
	return m.Run()
}

// tab is a page that is open in the browser.
type tab struct {
	t   *testing.T
	ctx context.Context

	mu     sync.Mutex
	errors []string // of the page, such as exceptions and what its security policy forbids
}

// open opens the page. The test fails if the page has errors, except for the ones that contain one of the texts in allowed.
func open(t *testing.T, url string, allowed ...string) *tab {
	t.Helper()
	if browser == nil {
		t.Skip("there is no Chrome or Chromium")
	}
	p := &tab{t: t}
	ctx, cancel := chromedp.NewContext(browser, chromedp.WithListener(func(e any) {
		text := ""
		switch e := e.(type) {
		case *runtime.EventExceptionThrown:
			text = e.ExceptionDetails.Text
			if o := e.ExceptionDetails.Exception; o != nil {
				text += " " + o.Description
			}
		case *log.EventEntryAdded:
			if e.Entry.Level == log.EntryLevelError {
				text = e.Entry.Text
			}
		}
		if text == "" {
			return
		}
		for _, a := range allowed {
			if strings.Contains(text, a) {
				return
			}
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.errors = append(p.errors, text)
	}))
	t.Cleanup(cancel)
	if err := chromedp.Do(ctx); err != nil { // opens the tab, and must not have a timeout
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(ctx, time.Minute)
	t.Cleanup(cancel)
	p.ctx = ctx
	enable := chromedp.Func(func(ctx context.Context, tab *chromedp.Target) error {
		_, err := cdp.Call(ctx, tab, log.Enable, cdp.Empty{})
		return err
	})
	if err := chromedp.Do(ctx, enable, chromedp.EmulateViewport(1200, 900), chromedp.Navigate(url)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, e := range p.errors {
			t.Errorf("the page has an error: %s", e)
		}
	})
	return p
}

// see waits until the JavaScript expression has the value.
func (p *tab) see(js string, want any) {
	p.t.Helper()
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false) // JSON.stringify doesn't do that either
	if err := e.Encode(want); err != nil {
		p.t.Fatal(err)
	}
	w := strings.TrimSpace(b.String())
	got := ""
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		// The page can be loading, and then nothing is there yet
		js := fmt.Sprintf(`(() => { try { return JSON.stringify(%s) ?? "undefined" } catch (e) { return String(e) } })()`, js)
		var err error
		if got, err = chromedp.Run(p.ctx, chromedp.Evaluate[string](js)); err != nil {
			got = err.Error()
		}
		if got == w {
			return
		}
	}
	p.t.Errorf("%s\n got %s\nwant %s", js, got, w)
}

// text waits until the element shows the text.
func (p *tab) text(selector, want string) {
	p.t.Helper()
	p.see(fmt.Sprintf(`document.querySelector(%q).innerText.trim()`, selector), want)
}

func (p *tab) do(actions ...chromedp.Action[chromedp.Void]) {
	p.t.Helper()
	if err := chromedp.Do(p.ctx, actions...); err != nil {
		p.t.Fatal(err)
	}
}

// cell is an expression for a cell of the table.
func cell(step, column string) string {
	return fmt.Sprintf(`(() => {
		const i = [...document.querySelectorAll("#head th")].findIndex(th => th.textContent === %q);
		return [...document.querySelectorAll("#rows tr")].find(tr => tr.cells[0].textContent === %q).cells[i].textContent;
	})()`, column, step)
}

// box is an expression for the box of a step.
func box(step string) string {
	return fmt.Sprintf(`[...document.querySelectorAll(".step")].find(b => b.querySelector(".key span").textContent === %q)`, step)
}

const (
	drawn = `[...document.querySelectorAll(".step")].map(b => b.querySelector(".key span").textContent)`
	faded = `[...document.querySelectorAll(".step.elsewhere")].map(b => b.querySelector(".key span").textContent)`
	rows  = `[...document.querySelectorAll("#rows tr")].map(tr => tr.cells[0].textContent)`
)

type object = map[string]any

// numbers makes the answers for a page. It gets the seconds since the start, which grow by one with each answer. So the numbers on the
// page don't depend on how fast the machine is.
type numbers func(second float64) object

// serve serves the real page with numbers that are made up.
func serve(t *testing.T, get numbers) string {
	t.Helper()
	page := http.StripPrefix("/pipeline", dashboard.Handler("unused", pipe.New()))
	var mu sync.Mutex
	second := 0.0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pipeline/stats" {
			page.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		second++
		all := get(second)
		if all == nil {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		for name, value := range (object{"kind": "pipeline", "name": "test", "now": second, "uptime": second, "steps": []object{}, "edges": []object{}}) {
			if _, ok := all[name]; !ok {
				all[name] = value
			}
		}
		_ = json.NewEncoder(w).Encode(all)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/pipeline/"
}

// step makes the numbers of a step. The ones in each grow with every second.
func step(key string, second float64, each, fixed object) object {
	s := object{"key": key, "replicas": 1}
	for _, name := range []string{"in", "out", "retries", "failed", "ackFailed", "lost", "limiterFailed", "late", "idle", "busy", "waiting", "blocked", "inFlight", "oldest"} {
		s[name] = 0
	}
	for name, value := range each {
		switch v := value.(type) {
		case int:
			s[name] = float64(v) * second
		case float64:
			s[name] = v * second
		}
	}
	for name, value := range fixed {
		s[name] = value
	}
	return s
}

func edge(from, to string, more ...object) object {
	e := object{"from": from, "to": to}
	for _, m := range more {
		for name, value := range m {
			e[name] = value
		}
	}
	return e
}
