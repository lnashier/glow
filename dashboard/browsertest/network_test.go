package browsertest

import (
	"fmt"
	"testing"
)

func lane(from string, second, idle, busy, blocked float64) object {
	return object{"from": from, "in": second, "idle": idle * second, "busy": busy * second, "blocked": blocked * second}
}

func TestNetwork(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		return object{
			"kind": "network",
			"steps": []object{
				step("feed", second, object{"out": 100, "busy": 1}, object{"distributor": true, "replicas": 0}),
				step("light", second, object{"out": 1, "busy": 1}, object{"replicas": 0}),
				step("join", second, object{"in": 41, "out": 41, "busy": 1, "idle": 2}, object{"replicas": 3,
					"lanes": []object{lane("feed", second, 0.03, 0.97, 0), lane("light", second, 0.98, 0.02, 0), lane("back", second, 0.99, 0.01, 0)}}),
				step("group", second, object{"in": 60, "out": 6}, object{"stream": true}),
				step("quits", second, nil, object{"state": "left"}),
				step("idle", second, nil, object{"state": "unused", "replicas": 0}),
				step("back", second, object{"in": 41, "idle": 1}, nil),
			},
			"edges": []object{
				edge("feed", "join", object{"items": 40 * second}), edge("feed", "group", object{"items": 60 * second}), edge("light", "join", object{"items": second}),
				edge("join", "back", object{"items": 41 * second}), edge("back", "join", object{"items": 0}), edge("back", "back"),
				edge("light", "quits", object{"paused": true}),
			},
		}
	}))
	p.see(`document.body.className`, "running")
	// The average of its links is only 33%
	p.text("#slowest", "join")
	p.text("#slowest-why", "97% busy with items from feed")
	p.see(cell("join", "Busy"), "33%")
	p.see(cell("join", "Busiest link"), "feed, 97%")
	p.see(`document.querySelector("#graph-title").innerText.trim()`, "Nodes")
	p.see(`document.querySelector("#head th").textContent`, "Node")
	p.see(`[...document.querySelectorAll(".tile")].filter(e => e.offsetParent).map(e => e.querySelector("h2").innerText.trim())`,
		[]string{"Slowest node", "Read per second", "Last failure"})
	p.text("#failure", "None")

	p.see(`[...document.querySelectorAll(".label")].map(e => e.textContent).sort()`, []string{"0/s", "1.0/s", "40/s", "41/s", "60/s", "paused"})
	p.see(box("feed")+`.querySelector(".times").textContent`, "shares")
	p.see(box("quits")+`.querySelector(".rate span:last-child").textContent`, "left")
	p.see(box("idle")+`.querySelector(".rate span:last-child").textContent`, "not used")
	p.see(box("group")+`.querySelector(".split").classList.contains("unknown")`, true)
	p.see(cell("group", "Busy"), "–")
	p.see(cell("quits", "State"), "has left")
	p.see(faded, []string{}) // a network has no other processes
	p.see(`document.querySelector("#only").hidden`, true)
}

func TestStuck(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		node := func(key, from string) object {
			return step(key, second, object{"blocked": 1}, object{"in": 5, "out": 5, "lanes": []object{lane(from, second, 0, 0, 1)}})
		}
		return object{"kind": "network", "steps": []object{node("a", "b"), node("b", "a")},
			"edges": []object{edge("a", "b", object{"items": 5}), edge("b", "a", object{"items": 5})}}
	}))
	p.text("#slowest", "⚠ Stuck")
	p.text("#slowest-why", "Nodes wait for each other, nothing moves")
}

func TestFailure(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(float64) object {
		return object{"kind": "network", "uptime": 3, "failure": object{"node": "charge", "ago": 61}, "problem": "Something is wrong.",
			"steps": []object{step("read", 3, object{"out": 1, "busy": 1}, object{"state": "done"}), step("charge", 3, object{"in": 1, "idle": 1}, object{"state": "failed"})},
			"edges": []object{edge("read", "charge", object{"items": 3})}}
	}))
	p.text("#state-text", "Stopped after 3.0 s")
	p.text("#failure", "⚠ charge")
	p.text("#failure-note", "1 min 1 s ago, see the log")
	p.see(box("charge")+`.querySelector(".rate .bad").textContent`, "⚠ failed")
	p.text("#problem", "Something is wrong.")
}

func TestTooLarge(t *testing.T) {
	t.Parallel()
	p := open(t, serve(t, func(second float64) object {
		var steps, edges []object
		for i := range 101 {
			steps = append(steps, step(fmt.Sprint("n", i), second, object{"in": 1, "idle": 1}, nil))
			if i > 0 {
				edges = append(edges, edge(fmt.Sprint("n", i-1), fmt.Sprint("n", i)))
			}
		}
		return object{"kind": "network", "steps": steps, "edges": edges}
	}))
	p.see(rows+`.length`, 101)
	p.see(`[document.querySelector("#large").hidden, document.querySelector("#scroll").hidden]`, []bool{false, true})
	p.see(cell("n100", "In/s"), "1.0")
}
