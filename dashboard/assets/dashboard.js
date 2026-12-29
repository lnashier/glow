"use strict";

const every = 1000;   // milliseconds between two requests
const span = 10;      // seconds that the rates cover
const mostSteps = 100, mostEdges = 1000; // a larger drawing takes long, and nobody could read it
const mostLabels = 40; // links of a network with their speed
const states = [["busy", "Busy"], ["waiting", "Waiting"], ["blocked", "Blocked"], ["idle", "Idle"]];
const $ = id => document.getElementById(id);

let samples = [];     // of the last seconds, the oldest one first
let shape = "";       // steps and edges of the pipeline
let drawn = "";       // what of them is drawn, and how
let elsewhere = new Set(); // steps that don't run in this process, see Pipeline.RunParts
let boxes = new Map();
let paths = [];
let labelled = [];    // links with their speed
let now = new Map();  // what is shown for each step
let hovered = null;
let shown = null;     // the slowest step
let fed = new Set();  // steps that get items from another one
let network = false;  // set if it is not a pipeline

// --- numbers ---

function count(n) {
  if (n < 10000) return n.toLocaleString("en");
  return new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 }).format(n);
}

function rate(n) {
  if (n === 0) return "0";
  if (n < 0.1) return "<0.1";
  return n < 10 ? n.toFixed(1) : count(Math.round(n));
}

function percent(x) {
  if (x > 0 && x < 0.01) return "<1%";
  return Math.round(x * 100) + "%";
}

function time(s) {
  if (s < 1) return Math.round(s * 1000) + " ms";
  if (s < 60) return (s < 10 ? s.toFixed(1) : Math.round(s)) + " s";
  if (s < 3600) return Math.floor(s / 60) + " min " + Math.floor(s % 60) + " s";
  if (s < 86400) return Math.floor(s / 3600) + " h " + Math.floor(s % 3600 / 60) + " min";
  return Math.floor(s / 86400) + " d " + Math.floor(s % 86400 / 3600) + " h";
}

// compare returns what has happened between two samples, for each step.
function compare(first, last) {
  const before = new Map(first.steps.map(s => [s.key, s]));
  const seconds = last.now - first.now;
  return new Map(last.steps.map(s => {
    const b = before.get(s.key);
    const d = { step: s, inRate: 0, outRate: 0, share: {}, active: 0 };
    if (seconds > 0) {
      d.inRate = (s.in - b.in) / seconds;
      d.outRate = (s.out - b.out) / seconds;
    }
    for (const [state] of states) d.active += s[state] - b[state];
    for (const [state] of states) d.share[state] = d.active > 0 ? (s[state] - b[state]) / d.active : 0;
    d.work = d.share.busy + d.share.waiting;
    d.link = null;
    // A node handles one item at a time for each link, so the busiest link tells whether it is at its limit
    for (const l of s.lanes ?? []) {
      const o = b.lanes?.find(o => o.from === l.from) ?? { idle: 0, busy: 0, blocked: 0 };
      const busy = l.busy - o.busy, all = busy + l.idle - o.idle + l.blocked - o.blocked;
      if (all > 0 && (!d.link || busy / all > d.link.busy)) d.link = { from: l.from, busy: busy / all };
    }
    if (d.link) d.work = d.link.busy;
    return [s.key, d];
  }));
}

const linkName = e => JSON.stringify([e.from, e.to]);

// flow returns the items per second of each link of a network.
function flow(first, last) {
  const before = new Map(first.edges.map(e => [linkName(e), e.items ?? 0])), seconds = last.now - first.now;
  return new Map(last.edges.map(e => [linkName(e), seconds > 0 ? ((e.items ?? 0) - (before.get(linkName(e)) ?? 0)) / seconds : 0]));
}

// --- drawing ---

function make(tag, name, text) {
  const e = document.createElement(tag);
  if (name) e.className = name;
  if (text !== undefined) e.textContent = text;
  return e;
}

function draw(data) {
  const graph = $("graph"), lines = $("lines");
  graph.querySelectorAll(".step, .label").forEach(e => e.remove());
  lines.replaceChildren();
  boxes = new Map();
  paths = [];
  fed = new Set(data.edges.filter(e => !e.queue).map(e => e.to));
  hide();
  const large = data.steps.length > mostSteps || data.edges.length > mostEdges;
  $("large").hidden = !large;
  $("scroll").hidden = large || data.steps.length === 0;
  if (large || data.steps.length === 0) return;
  const l = layout(data.steps, data.edges);
  graph.style.width = l.width + "px";
  graph.style.height = l.height + "px";

  const add = (edge, d, arrow, kind) => {
    for (const [shape, name] of [[d, kind], [arrow, "arrow " + kind]]) {
      const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
      path.setAttribute("d", shape);
      path.setAttribute("class", name);
      lines.append(path);
      paths.push({ path, edge });
    }
  };
  const labels = [];
  const write = (edge, x, y, text) => {
    const label = make("span", "label", text);
    label.style.left = x + "px";
    label.style.top = y + "px";
    graph.append(label);
    labels.push({ label, edge });
  };
  for (const { edge, up, points } of l.lines) {
    const kind = edge.failed ? "failed" : edge.queue ? "queue" : edge.paused ? "paused" : "";
    const away = elsewhere.has(edge.from) && elsewhere.has(edge.to) ? " elsewhere" : "";
    const last = points.length - 1;
    let d = "";
    points.forEach(([x, y], i) => {
      // Leave room for the arrow
      if (i === 0) d = `M${x},${up ? y + 6 : y}`;
      else if (i % 2 === 0) d += ` V${y}`;
      else {
        const [x0, y0] = points[i - 1], middle = (y0 + y) / 2;
        d += ` C${x0},${middle} ${x},${middle} ${x},${i === last && !up ? y - 6 : y}`;
      }
    });
    const [x, y] = points[up ? 0 : last];
    add(edge, d, up ? `M${x - 4},${y + 8} h8 l-4,-7 z` : `M${x - 4},${y - 8} h8 l-4,7 z`, kind + away);
    const [[x0, y0], [x1, y1]] = up ? points.slice(-2) : points;
    const text = edge.failed || edge.queue || edge.paused ? kind : "";
    if (text || network && data.edges.length <= mostLabels) write(edge, (x0 + x1) / 2, (y0 + y1) / 2 - 2, text);
  }
  for (const { edge, node } of l.loops) {
    const x = node.x + width / 2, y = node.y + height / 2;
    add(edge, `M${x},${y + 14} h6 q8,0 8,-8 v-12 q0,-8 -8,-8 h-1`, `M${x + 7},${y - 18} v8 l-7,-4 z`, edge.paused ? "paused" : "");
  }
  labelled = labels;

  for (const s of data.steps) {
    const n = l.nodes.get(s.key);
    const box = make("button", "step" + (fed.has(s.key) ? "" : " reads") + (elsewhere.has(s.key) ? " elsewhere" : ""));
    box.type = "button";
    Object.assign(box.style, { left: n.x - width / 2 + "px", top: n.y + "px", width: width + "px", height: height + "px" });
    const key = make("span", "key"), line = make("span", "rate"), split = make("span", "split");
    const most = network ? "" : s.replicas > 1 ? "×" + s.replicas : "";
    key.append(make("span", "", s.key), make("span", "times", s.distributor ? "shares" : most));
    const speed = make("span"), note = make("span");
    line.append(speed, note);
    const parts = states.map(([state]) => make("span", "part " + state));
    split.append(...parts);
    box.append(key, line, split);
    box.addEventListener("pointerenter", () => show(s.key));
    box.addEventListener("pointerleave", hide);
    box.addEventListener("focus", () => show(s.key));
    box.addEventListener("blur", hide);
    graph.append(box);
    boxes.set(s.key, { box, speed, note, split, parts });
  }
  // If the drawing is wider than the page, begin where the pipeline does
  const first = data.steps.find(s => !fed.has(s.key)) ?? data.steps[0];
  $("scroll").scrollLeft = l.nodes.get(first.key).x + 20 - $("scroll").clientWidth / 2;
}

function show(key) {
  hovered = key;
  const near = new Set([key]);
  for (const { edge } of paths) {
    if (edge.from === key) near.add(edge.to);
    if (edge.to === key) near.add(edge.from);
  }
  boxes.forEach((b, k) => b.box.classList.toggle("dim", !near.has(k)));
  for (const { path, edge } of paths) path.classList.toggle("dim", edge.from !== key && edge.to !== key);
  tip();
}

function hide() {
  hovered = null;
  boxes.forEach(b => b.box.classList.remove("dim"));
  for (const { path } of paths) path.classList.remove("dim");
  $("tip").hidden = true;
}

function tip() {
  const d = now.get(hovered), b = boxes.get(hovered);
  if (!d || !b) return;
  const s = d.step, t = $("tip");
  t.replaceChildren(make("b", "", s.key));
  if (elsewhere.has(s.key)) t.append(make("p", "note", "Another process runs this step. This one only knows that it exists."));
  const line = (name, value, state) => {
    const row = make("div"), left = make("span");
    if (state) left.append(make("i", state));
    left.append(name);
    row.append(left, make("span", "", value));
    t.append(row);
  };
  if (elsewhere.has(s.key)) { /* there are no numbers */ }
  else if (s.stream) line("Reads the items itself", "times are not known");
  else for (const [state, name] of used()) {
    if (state === "busy" && !fed.has(hovered)) line("Reading or waiting for input", percent(d.share.busy), "idle");
    else line(name, percent(d.share[state]), state);
  }
  if (network) {
    if (s.lanes?.length > 1 && d.link) line("Busiest link", `${d.link.from}, ${percent(d.link.busy)}`);
    if (s.distributor) line("Shares its items", "each goes to one link");
    if (s.state) line("State", words[s.state]);
  } else if (s.replicas > 1) line("Replicas", count(s.replicas));
  if (!elsewhere.has(s.key)) line("In", `${count(s.in)} (${rate(d.inRate)}/s)`);
  if (!elsewhere.has(s.key)) line("Out", `${count(s.out)} (${rate(d.outRate)}/s)`);
  for (const [name, n] of [["Retries", s.retries], ["Failed", s.failed], ["Late", s.late], ["Ack failed", s.ackFailed], ["Taken back", s.lost], ["Limiter failed", s.limiterFailed]]) {
    if (n > 0) line(name, count(n));
  }
  if (s.inFlight > 0) {
    line("In progress", count(s.inFlight));
    line("Oldest", time(s.oldest));
  }
  t.hidden = false;
  const box = b.box.getBoundingClientRect(), size = t.getBoundingClientRect();
  let x = box.right + 10;
  if (x + size.width > innerWidth - 8) x = box.left - size.width - 10;
  if (x < 8) x = Math.max(8, Math.min(box.left, innerWidth - size.width - 8));
  t.style.left = x + "px";
  t.style.top = Math.max(8, Math.min(box.top, innerHeight - size.height - 8)) + "px";
}

// --- what is shown ---

const words = { left: "has left", failed: "has failed", done: "is done", unused: "is not used" };

// used returns what a step can do. Nodes of a network don't wait for limits or retries.
const used = () => network ? states.filter(([state]) => state !== "waiting") : states;

// update shows new numbers. With again, they are the same as before, and only the drawing changes.
function update(data, again = false) {
  network = data.kind === "network";
  document.documentElement.classList.toggle("network", network);
  $("problem").hidden = !data.problem;
  $("problem").textContent = data.problem ?? "";
  links(data.links ?? []);
  const next = JSON.stringify([data.steps.map(s => [s.key, s.replicas, s.distributor]), data.edges.map(e => ({ ...e, items: 0 }))]);
  if (next !== shape) {
    samples = [];
    shape = next;
  }
  // The process was started again if a number goes down
  const last = samples.at(-1);
  if (last && (data.now < last.now || data.steps.some((s, i) => s.in < last.steps[i].in || s.out < last.steps[i].out))) samples = [];
  if (!again) samples.push(data);
  while (samples.length > 2 && data.now - samples[1].now >= span) samples.shift();
  now = compare(samples[0], data);

  const recent = samples.length > 1 ? compare(samples.at(-2), data) : now;
  const running = [...recent.values()].some(d => d.active > 0);
  // Every step of a part that runs is at least idle, so one without any time belongs to another process
  const spent = s => states.reduce((sum, [state]) => sum + s[state], 0);
  const ran = samples.length > 1 && running ? s => now.get(s.key).active > 0 : s => spent(s) > 0;
  elsewhere = new Set(network || !data.steps.some(ran) ? [] : data.steps.filter(s => !ran(s)).map(s => s.key));
  $("only").hidden = elsewhere.size === 0;
  const only = elsewhere.size > 0 && $("only-here").checked;
  const steps = data.steps.filter(s => !only || !elsewhere.has(s.key)), keys = new Set(steps.map(s => s.key));
  const view = { steps, edges: data.edges.filter(e => keys.has(e.from) && keys.has(e.to)) };
  const look = JSON.stringify([shape, only, [...elsewhere]]);
  if (look !== drawn) {
    drawn = look;
    draw(view);
  }
  const text = data.steps.length === 0 ? "Nothing to show" : running ? "Running for " + time(data.uptime)
    : samples.length < 2 ? "Connecting…" : data.uptime > 0 ? "Stopped after " + time(data.uptime) : "Not started";
  state(running ? "running" : "", text);
  $("name").textContent = data.name;
  document.title = data.name;
  summary(data, running);

  for (const s of data.steps) {
    const d = now.get(s.key), b = boxes.get(s.key);
    if (!b) continue;
    if (elsewhere.has(s.key)) {
      b.speed.textContent = "not in this process";
      b.box.setAttribute("aria-label", s.key + ", not in this process");
      continue;
    }
    const speed = rate(Math.max(d.inRate, d.outRate));
    b.speed.textContent = speed + "/s";
    b.note.textContent = s.failed > 0 ? "⚠ " + count(s.failed) + " failed" : s.state === "failed" ? "⚠ failed" : running && s.state ? words[s.state].replace(/^\w+ /, "") : "";
    b.note.className = s.failed > 0 || s.state === "failed" ? "bad" : "";
    b.split.classList.toggle("unknown", s.stream === true);
    states.forEach(([state], i) => {
      b.parts[i].style.flex = d.active > 0 ? `${d.share[state]} 0 0` : state === "idle" ? "1" : "0";
      b.parts[i].hidden = d.active > 0 ? d.share[state] < 0.005 : state !== "idle";
    });
    b.box.setAttribute("aria-label", `${s.key}, ${speed} items per second, ` + (s.stream ? "times are not known"
      : used().map(([state, name]) => name + " " + percent(d.share[state])).join(", ")) + (b.note.textContent ? ", " + b.note.textContent : ""));
  }
  if (network) {
    const speeds = flow(samples[0], data);
    for (const { label, edge } of labelled) if (!edge.paused) label.textContent = rate(speeds.get(linkName(edge))) + "/s";
  }
  table(view);
  if (hovered) tip();
}

let linked = ""; // the links that are shown

function links(all) {
  const next = JSON.stringify(all);
  if (next === linked) return;
  linked = next;
  $("links").hidden = all.length === 0;
  $("links").replaceChildren(...all.map(({ name, url }) => {
    const a = make("a", "", name), here = new URL(url, location.href);
    a.href = url;
    if (here.origin === location.origin && here.pathname === location.pathname) a.setAttribute("aria-current", "page");
    return a;
  }));
}

function summary(data, running) {
  // The function of a first step also waits for its input, so being busy doesn't mean that it is slow
  let slowest = null, most = 0;
  for (const d of now.values()) {
    if (!fed.has(d.step.key) || d.step.stream || d.work < 0.5) continue;
    // Stay with the one from before unless the difference is clear, or it would jump between steps that are equally slow
    const work = d.work + (d.step.key === shown ? 0.05 : 0);
    if (!slowest || work > most) { slowest = d; most = work; }
  }
  if (!running) slowest = null;
  shown = slowest?.step.key;
  const known = samples.length > 1;
  boxes.forEach((b, key) => b.box.classList.toggle("slowest", slowest?.step.key === key));
  // In a cycle, all nodes can end up waiting for each other
  const stuck = known && network && running && !slowest && [...now.values()].some(d => d.share.blocked > 0.95) &&
    [...now.values()].every(d => d.inRate === 0 && d.outRate === 0);
  $("slowest").textContent = slowest ? slowest.step.key : stuck ? "⚠ Stuck" : known ? "None" : "–";
  $("slowest").title = slowest ? slowest.step.key : "";
  $("slowest-why").textContent = !known ? "Measuring…" : !running ? `The ${network ? "network" : "pipeline"} is not running`
    : stuck ? "Nodes wait for each other, nothing moves" : !slowest ? `Every ${network ? "node" : "step"} has time left` : why(slowest);

  const targets = new Set(data.edges.map(e => e.to));
  let first = data.steps.filter(s => !targets.has(s.key));
  // A process that runs only a later part reads from the queue before it
  if (first.every(s => s.out === 0)) first = data.steps.filter(s => !fed.has(s.key) && s.out > 0);
  const sum = f => first.reduce((n, s) => n + f(s), 0);
  $("read").textContent = known ? rate(sum(s => now.get(s.key).outRate)) : "–";
  $("read-total").textContent = count(sum(s => s.out)) + " in total";
  if (network) {
    $("failure").textContent = data.failure ? "⚠ " + data.failure.node : "None";
    $("failure-note").textContent = data.failure ? time(Math.floor(data.failure.ago)) + " ago, see the log" : "An error ends the run";
    return;
  }

  const failed = data.steps.reduce((n, s) => n + s.failed, 0), retries = data.steps.reduce((n, s) => n + s.retries, 0);
  $("failed").textContent = (failed > 0 ? "⚠ " : "") + count(failed);
  const unsettled = data.steps.reduce((n, s) => n + s.ackFailed, 0);
  $("failed-note").textContent = count(retries) + (retries === 1 ? " retry" : " retries") + (unsettled > 0 ? `, ${count(unsettled)} acks failed` : "");

  const flight = data.steps.reduce((n, s) => n + s.inFlight, 0), oldest = Math.max(0, ...data.steps.map(s => s.oldest));
  if (flight > 0) $("flight-tile").hidden = false;
  $("flight").textContent = count(flight);
  $("flight-note").textContent = flight > 0 ? "oldest for " + time(oldest) : "nothing to acknowledge";
}

function why(d) {
  if (d.link) {
    const more = d.step.lanes.length > 1 ? ` with items from ${d.link.from}` : "";
    return percent(d.link.busy) + " busy" + more;
  }
  if (d.share.waiting > d.share.busy) return `${percent(d.share.waiting)} of the time waiting for a limit or a retry`;
  return `${percent(d.share.busy)} busy` + (d.step.replicas > 1 ? ` with ${d.step.replicas} replicas` : ", with one replica");
}

// Each column has a title, a text and, if needed, a class for the cell.
const some = n => n ? "" : "zero", bad = n => n ? "bad" : "zero", all = n => n.toLocaleString("en");
const share = (state, title) => [title, d => d.step.stream ? "–" : percent(d.share[state]), d => d.step.stream || d.share[state] === 0 ? "zero" : ""];
const both = [["In/s", d => rate(d.inRate)], ["Out/s", d => rate(d.outRate)], ["In", d => all(d.step.in)], ["Out", d => all(d.step.out)]];
const columns = {
  pipeline: [
    ["Replicas", d => d.step.replicas], ...both, ...states.map(([state, title]) => share(state, title)),
    ["Retries", d => all(d.step.retries), d => some(d.step.retries)],
    ["Failed", d => all(d.step.failed), d => bad(d.step.failed)],
    ["Late", d => all(d.step.late), d => bad(d.step.late)],
    ["Ack failed", d => all(d.step.ackFailed), d => bad(d.step.ackFailed)],
    ["Taken back", d => all(d.step.lost), d => bad(d.step.lost)],
    ["Limiter failed", d => all(d.step.limiterFailed), d => bad(d.step.limiterFailed)],
    ["In progress", d => all(d.step.inFlight), d => some(d.step.inFlight)],
    ["Oldest", d => d.step.inFlight ? time(d.step.oldest) : "–", d => some(d.step.inFlight)],
  ],
  network: [
    ["Links in", d => d.step.replicas, d => some(d.step.replicas)], ...both,
    share("busy", "Busy"), share("blocked", "Blocked"), share("idle", "Idle"),
    ["Busiest link", d => d.link ? `${d.link.from}, ${percent(d.link.busy)}` : "–", d => d.link ? "" : "zero"],
    ["State", d => d.step.state ? words[d.step.state] : "–", d => d.step.state === "failed" ? "bad" : d.step.state ? "" : "zero"],
  ],
};

function table(data) {
  const used = columns[network ? "network" : "pipeline"];
  $("head").replaceChildren(make("th", "", network ? "Node" : "Step"), ...used.map(([title]) => make("th", "n", title)));
  $("rows").replaceChildren(...data.steps.map(s => {
    const d = now.get(s.key), tr = make("tr", elsewhere.has(s.key) ? "elsewhere" : "");
    tr.append(make("td", "", s.key), ...used.map(([, text, name]) => make("td", "n " + (name ? name(d) : ""), text(d))));
    return tr;
  }));
}

function state(name, text) {
  document.body.className = name;
  if ($("state-text").textContent !== text) $("state-text").textContent = text;
}

async function poll() {
  if (!document.hidden) {
    try {
      const r = await fetch("stats", { cache: "no-store", signal: AbortSignal.timeout(5000) });
      if (!r.ok) throw new Error(r.status);
      update(await r.json());
    } catch (e) {
      const last = samples.at(-1);
      state("lost", last ? "No connection, these numbers are old" : "No connection");
      console.warn(e);
    }
  }
  setTimeout(poll, every);
}

const saved = "glow-only-here";
try { $("only-here").checked = localStorage.getItem(saved) === "yes"; } catch { /* the browser doesn't allow it */ }
$("only-here").addEventListener("change", () => {
  try { localStorage.setItem(saved, $("only-here").checked ? "yes" : "no"); } catch { /* see above */ }
  if (samples.length) update(samples.at(-1), true);
});

addEventListener("scroll", () => { if (hovered) tip(); }, { passive: true, capture: true });
poll();
