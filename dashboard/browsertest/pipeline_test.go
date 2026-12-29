package browsertest

import (
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// orders is a pipeline with a slow step.
func orders(second float64) object {
	return object{
		"steps": []object{
			step("read", second, object{"out": 1500, "busy": 0.25, "blocked": 0.75}, object{"inFlight": 40, "oldest": 75.4, "lost": 6}),
			step("price", second, object{"in": 1500, "out": 1498, "busy": 3.6, "waiting": 0.2, "idle": 0.2, "failed": 2, "retries": 7}, object{"replicas": 4, "late": 3}),
			step("store", second, object{"in": 1498, "busy": 0.3, "idle": 0.7}, object{"ackFailed": 0}),
			step("reject", second, object{"in": 2, "idle": 1}, nil),
		},
		"edges": []object{edge("read", "price"), edge("price", "store"), edge("price", "reject", object{"failed": true})},
	}
}

func TestNumbers(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, orders))
	p.see(`document.title`, "test")
	p.see(`document.body.className`, "running")
	p.text("#slowest", "price")
	p.text("#slowest-why", "90% busy with 4 replicas")
	p.text("#read", "1,500")
	p.text("#flight", "40")
	p.text("#flight-note", "oldest for 1 min 15 s")
	p.see(`document.querySelector("#failed").innerText.startsWith("⚠ ")`, true)
	p.see(`document.querySelector("#failed-note").innerText.endsWith(" retries")`, true)
	p.see(`document.querySelector("#problem").hidden`, true)
	p.see(`document.querySelector("#only").hidden`, true) // everything runs here
	p.see(`document.querySelector("#links").hidden`, true)

	p.see(drawn, []string{"read", "price", "store", "reject"})
	p.see(`[...document.querySelectorAll(".step.slowest .key span:first-child")].map(e => e.textContent)`, []string{"price"})
	p.see(box("price")+`.querySelector(".rate span").textContent`, "1,500/s")
	p.see(box("price")+`.querySelector(".times").textContent`, "×4")
	p.see(`[...`+box("price")+`.querySelectorAll(".part")].map(e => Math.round(100 * parseFloat(e.style.flexGrow)))`, []int{90, 5, 0, 5})
	p.see(`document.querySelectorAll("#lines path.failed:not(.arrow)").length`, 1)
	p.see(`[...document.querySelectorAll(".label")].map(e => e.textContent)`, []string{"failed"})

	for column, want := range map[string]string{"Replicas": "4", "In/s": "1,500", "Out/s": "1,498", "Busy": "90%", "Waiting": "5%", "Blocked": "0%", "Idle": "5%", "Late": "3"} {
		p.see(cell("price", column), want)
	}
	p.see(cell("read", "In progress"), "40")
	p.see(cell("read", "Taken back"), "6")
	p.see(cell("store", "Taken back"), "0")
	p.see(cell("read", "Oldest"), "1 min 15 s")
	p.see(cell("store", "Oldest"), "–")
}

// The first step also waits for its input, so it isn't slow only because it is busy.
func TestNoSlowestStep(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		return object{"steps": []object{
			step("read", second, object{"out": 5, "busy": 1}, nil),
			step("store", second, object{"in": 5, "busy": 0.49, "idle": 0.51}, nil),
		}, "edges": []object{edge("read", "store")}}
	}))
	p.text("#read", "5.0")
	p.text("#slowest", "None")
	p.text("#slowest-why", "Every step has time left")
	p.see(`document.querySelectorAll(".step.slowest").length`, 0)
}

func TestWaitingStep(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		return object{"steps": []object{
			step("read", second, object{"out": 5, "busy": 1}, nil),
			step("call", second, object{"in": 5, "busy": 0.2, "waiting": 0.7, "idle": 0.1}, nil),
		}, "edges": []object{edge("read", "call")}}
	}))
	p.text("#slowest", "call")
	p.text("#slowest-why", "70% of the time waiting for a limit or a retry")
}

// After the process was started again, its numbers begin at zero. No rate may be negative or far too high because of that.
func TestRestart(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		if second > 4 {
			second -= 4
		}
		o := orders(second)
		o["now"], o["uptime"] = second, second
		return o
	}))
	p.text("#read", "1,500")
	p.see(`(() => { window.bad ??= []; const r = document.querySelector("#read").textContent; if (r !== "1,500" && r !== "–") window.bad.push(r);
		return document.querySelector("#read-total").textContent })()`, "9,000 in total")
	p.see(`window.bad`, []string{})
	p.text("#read", "1,500")
}

func TestStates(t *testing.T) {
	t.Parallel()
	steps := func(second float64) []object {
		return []object{step("read", second, object{"out": 5, "busy": 1}, nil), step("store", second, object{"in": 5, "idle": 1}, nil)}
	}
	edges := []object{edge("read", "store")}
	for name, tc := range map[string]struct {
		get         numbers
		state, text string
	}{
		"not started": {func(float64) object { return object{"steps": steps(0), "edges": edges, "uptime": 0} }, "", "Not started"},
		"stopped":     {func(float64) object { return object{"steps": steps(90), "edges": edges, "uptime": 90} }, "", "Stopped after 1 min 30 s"},
		"running":     {func(s float64) object { return object{"steps": steps(s), "edges": edges, "uptime": 7205} }, "running", "Running for 2 h 0 min"},
		"empty":       {func(float64) object { return object{} }, "", "Nothing to show"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := open(t, serve(t, tc.get))
			p.text("#state-text", tc.text)
			p.see(`document.body.className`, tc.state)
		})
	}
}

func TestConnectionLost(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		if second > 3 && second < 7 {
			return nil
		}
		return orders(second)
	}), "503")
	p.text("#read", "1,500")
	p.text("#state-text", "No connection, these numbers are old")
	p.see(`document.body.className`, "lost")
	p.text("#read", "1,500") // the old ones stay
	p.see(`document.body.className`, "running")
}

// half has the steps of a process that runs only the part after the queue.
func half(second float64) object {
	return object{
		"steps": []object{
			step("photos", second, nil, nil),
			step("resize", second, nil, object{"replicas": 4}),
			step("previews", second, nil, nil),
			step("previews-receive", second, object{"out": 90, "busy": 1}, nil),
			step("previews-decode", second, object{"in": 90, "out": 90, "idle": 1}, nil),
			step("unused", second, object{"idle": 1}, nil),
			step("store", second, object{"in": 90, "busy": 0.5, "idle": 0.5}, nil),
		},
		"edges": []object{edge("photos", "resize"), edge("resize", "previews"), edge("previews", "previews-receive", object{"queue": true}),
			edge("previews-receive", "previews-decode"), edge("previews-decode", "unused", object{"failed": true}), edge("previews-decode", "store")},
	}
}

func TestOtherProcess(t *testing.T) {
	t.Parallel()
	here, away := []string{"previews-receive", "previews-decode", "unused", "store"}, []string{"photos", "resize", "previews"}
	all := append(append([]string{}, away...), here...)
	p := open(t, serve(t, half))

	// Steps of the other process are faded. One that runs here and has nothing to do is not
	p.see(drawn, all)
	p.see(faded, away)
	p.see(box("resize")+`.querySelector(".rate span").textContent`, "not in this process")
	p.see(box("resize")+`.getAttribute("aria-label")`, "resize, not in this process")
	p.see(box("unused")+`.querySelector(".rate span").textContent`, "0/s")
	p.see(`getComputedStyle(`+box("resize")+`).opacity < 1 && getComputedStyle(`+box("store")+`).opacity === "1"`, true)
	p.see(`document.querySelectorAll("#rows tr.elsewhere").length`, len(away))
	p.see(`document.querySelectorAll("#lines path.elsewhere:not(.arrow)").length`, 2)
	p.text("#read", "90") // what it takes from the queue

	// The switch hides them
	p.see(`document.querySelector("#only").hidden`, false)
	p.do(chromedp.Click("#only-here"))
	p.see(drawn, here)
	p.see(rows, here)
	p.see(faded, []string{})
	p.see(`document.querySelectorAll("#lines path:not(.arrow)").length`, 3)
	p.text("#read", "90")

	// It stays that way after the page is loaded again
	p.do(chromedp.Reload())
	p.see(`document.querySelector("#only-here").checked`, true)
	p.see(drawn, here)

	// And back
	p.do(chromedp.Click("#only-here"))
	p.see(drawn, all)
	p.see(faded, away)
	p.see(rows, all)
	p.do(chromedp.Reload())
	p.see(drawn, all)
}

func TestLinks(t *testing.T) {
	t.Parallel()
	other := serve(t, func(second float64) object { return object{"name": "the other page"} })
	p := open(t, serve(t, func(second float64) object {
		o := orders(second)
		o["links"] = []object{{"name": "1: this", "url": "/pipeline/"}, {"name": "2: other", "url": other}}
		return o
	}))
	const links = `[...document.querySelectorAll("#links a")]`
	p.see(links+`.map(a => a.textContent)`, []string{"1: this", "2: other"})
	p.see(links+`.map(a => a.getAttribute("aria-current"))`, []any{"page", nil})
	p.see(links+`[1].href`, other)
	p.do(chromedp.Click("#links a:nth-child(2)"))
	p.see(`location.href`, other)
	p.text("#name", "the other page")
	p.see(`document.querySelector("#links").hidden`, true)
}

// Point at a step, or get there with the keyboard.
func TestDetails(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, orders))
	p.text("#read", "1,500")
	p.see(`document.querySelector("#tip").hidden`, true)
	p.do(chromedp.Focus(".step:nth-of-type(2)"))
	p.see(`document.querySelector("#tip b").textContent`, "price")
	p.see(`document.querySelector("#tip").innerText.replace(/\s+/g, " ").includes("Busy 90% Waiting 5% Blocked 0% Idle 5% Replicas 4")`, true)
	p.see(`[...document.querySelectorAll(".step.dim .key span:first-child")].map(e => e.textContent)`, []string{})
	p.do(chromedp.KeyEvent(kb.Tab)) // to store, which has only one neighbor
	p.see(`document.querySelector("#tip b").textContent`, "store")
	p.see(`[...document.querySelectorAll(".step.dim .key span:first-child")].map(e => e.textContent)`, []string{"read", "reject"})
	p.do(chromedp.Blur(".step:focus"))
	p.see(`document.querySelector("#tip").hidden`, true)
	p.see(`document.querySelectorAll(".dim").length`, 0)
}

// Names can come from anywhere, so they are always shown as text.
func TestNamesAreText(t *testing.T) {
	t.Parallel()
	const bad = `<img src=x onerror="document.title='hacked'">`
	p := open(t, serve(t, func(second float64) object {
		return object{"name": bad, "problem": bad, "links": []object{{"name": bad, "url": "javascript:document.title='hacked'"}}, "steps": []object{
			step(bad, second, object{"out": 5, "busy": 1}, nil), step("store", second, object{"in": 5, "idle": 1}, nil),
		}, "edges": []object{edge(bad, "store")}}
	}), "Content Security Policy")
	p.text("#read", "5.0")
	p.text("#name", bad)
	p.text("#problem", bad)
	p.do(chromedp.Focus(".step"))
	p.see(`document.querySelector("#tip b").textContent`, bad)
	p.see(rows, []string{bad, "store"})
	p.do(chromedp.Click("#links a"))
	p.see(`[document.querySelectorAll("img").length, document.title]`, []any{0, bad})
}

func TestSmallScreen(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, half))
	p.do(chromedp.EmulateViewport(375, 700), chromedp.Reload())
	p.see(drawn+`.length`, 7)
	p.see(`document.documentElement.scrollWidth <= innerWidth`, true)
	p.see(`(() => { const b = `+box("photos")+`.getBoundingClientRect(); return b.left >= 0 && b.right <= innerWidth })()`, true)
}
