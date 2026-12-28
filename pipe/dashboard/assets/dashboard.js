"use strict";

const every = 1000;   // milliseconds between two requests
const span = 10;      // seconds that the rates cover
const states = [["busy", "Busy"], ["waiting", "Waiting"], ["blocked", "Blocked"], ["idle", "Idle"]];
const $ = id => document.getElementById(id);

let samples = [];     // of the last seconds, the oldest one first
let shape = "";       // steps and edges that are drawn
let boxes = new Map();
let paths = [];
let now = new Map();  // what is shown for each step
let hovered = null;
let fed = new Set();  // steps that get items from another one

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
    return [s.key, d];
  }));
}

// --- layout ---

const width = 190, height = 74, gapX = 28, gapY = 52;

// layout puts each step below the ones it gets items from. An edge that skips a row gets a narrow place in it, so that it doesn't
// run through a step.
function layout(steps, edges) {
  const nodes = new Map(steps.map(s => [s.key, { key: s.key, row: 0, w: width, up: [], down: [] }]));
  // Steps come after the ones they depend on
  for (const s of steps) {
    for (const e of edges) {
      if (e.to === s.key) nodes.get(e.to).row = Math.max(nodes.get(e.to).row, nodes.get(e.from).row + 1);
    }
  }
  const rows = [];
  const put = n => (rows[n.row] ??= []).push(n);
  nodes.forEach(put);
  const routes = edges.map(e => {
    const from = nodes.get(e.from), to = nodes.get(e.to), via = [from];
    for (let row = from.row + 1; row < to.row; row++) {
      const n = { row, w: 16, up: [], down: [] };
      put(n);
      via.push(n);
    }
    via.push(to);
    for (let i = 1; i < via.length; i++) {
      via[i - 1].down.push(via[i]);
      via[i].up.push(via[i - 1]);
    }
    return { edge: e, via };
  });

  const place = row => row.forEach((n, i) => { n.at = i; });
  rows.forEach(place);
  const mean = (list, f) => list.reduce((sum, n) => sum + f(n), 0) / list.length;
  const crossings = () => {
    let n = 0;
    for (const row of rows) {
      const links = row.flatMap(a => a.down.map(b => [a.at, b.at]));
      for (let i = 0; i < links.length; i++) {
        for (let j = 0; j < i; j++) if ((links[i][0] - links[j][0]) * (links[i][1] - links[j][1]) < 0) n++;
      }
    }
    return n;
  };
  let best = crossings(), order = rows.map(r => [...r]);
  for (let round = 0; round < 12 && best > 0; round++) {
    const down = round % 2 === 0;
    for (const row of down ? rows : [...rows].reverse()) {
      for (const n of row) {
        const near = down ? n.up : n.down;
        n.want = near.length ? mean(near, m => m.at) : n.at;
      }
      row.sort((a, b) => a.want - b.want || a.at - b.at);
      place(row);
    }
    const c = crossings();
    if (c < best) { best = c; order = rows.map(r => [...r]); }
  }
  order.forEach(place);

  // Move each one towards the middle of its neighbours, as far as the others in its row allow
  for (const row of order) {
    let x = 0;
    for (const n of row) { n.x = x + n.w / 2; x += n.w + gapX; }
    for (const n of row) n.x -= (x - gapX) / 2;
  }
  for (let round = 0; round < 31; round++) {
    for (const row of round % 2 ? [...order].reverse() : order) {
      const want = row.map(n => {
        const near = round % 2 ? n.down : n.up;
        return near.length ? mean(near, m => m.x) : n.x;
      });
      const left = [...want], right = [...want];
      const apart = i => (row[i].w + row[i - 1].w) / 2 + gapX;
      for (let i = 1; i < row.length; i++) left[i] = Math.max(left[i], left[i - 1] + apart(i));
      for (let i = row.length - 2; i >= 0; i--) right[i] = Math.min(right[i], right[i + 1] - apart(i + 1));
      row.forEach((n, i) => { n.x = (left[i] + right[i]) / 2; });
    }
  }
  const all = order.flat();
  const min = Math.min(...all.map(n => n.x - n.w / 2)), max = Math.max(...all.map(n => n.x + n.w / 2));
  for (const n of all) { n.x -= min; n.y = n.row * (height + gapY); }
  return { nodes, routes, width: max - min, height: order.length * (height + gapY) - gapY };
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
  if (data.steps.length === 0) return;
  const l = layout(data.steps, data.edges);
  graph.style.width = l.width + "px";
  graph.style.height = l.height + "px";

  for (const { edge, via } of l.routes) {
    const kind = edge.failed ? "failed" : edge.queue ? "queue" : "";
    const end = via.at(-1);
    let d = `M${via[0].x},${via[0].y + height}`, x = via[0].x, y = via[0].y + height;
    for (const n of via.slice(1)) {
      const middle = (y + n.y) / 2;
      d += ` C${x},${middle} ${n.x},${middle} ${n.x},${n === end ? n.y - 6 : n.y}`;
      if (n !== end) d += ` V${n.y + height}`;
      x = n.x; y = n.y + height;
    }
    for (const [shape, name] of [[d, kind], [`M${end.x - 4},${end.y - 8} h8 l-4,7 z`, "arrow " + kind]]) {
      const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
      path.setAttribute("d", shape);
      path.setAttribute("class", name);
      lines.append(path);
      paths.push({ path, edge });
    }
    if (kind) {
      const label = make("span", "label", kind);
      label.style.left = (via[0].x + via[1].x) / 2 + "px";
      label.style.top = via[0].y + height + gapY / 2 - 2 + "px";
      graph.append(label);
    }
  }

  for (const s of data.steps) {
    const n = l.nodes.get(s.key);
    const box = make("button", fed.has(s.key) ? "step" : "step reads");
    box.type = "button";
    Object.assign(box.style, { left: n.x - width / 2 + "px", top: n.y + "px", width: width + "px", height: height + "px" });
    const key = make("span", "key"), line = make("span", "rate"), split = make("span", "split");
    key.append(make("span", "", s.key), make("span", "times", s.replicas > 1 ? "×" + s.replicas : ""));
    const speed = make("span"), bad = make("span", "bad");
    line.append(speed, bad);
    const parts = states.map(([state]) => make("span", "part " + state));
    split.append(...parts);
    box.append(key, line, split);
    box.addEventListener("pointerenter", () => show(s.key));
    box.addEventListener("pointerleave", hide);
    box.addEventListener("focus", () => show(s.key));
    box.addEventListener("blur", hide);
    graph.append(box);
    boxes.set(s.key, { box, speed, bad, parts });
  }
  // If the drawing is wider than the page, begin where the pipeline does
  $("scroll").scrollLeft = l.nodes.get(data.steps[0].key).x + 20 - $("scroll").clientWidth / 2;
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
  const line = (name, value, state) => {
    const row = make("div"), left = make("span");
    if (state) left.append(make("i", state));
    left.append(name);
    row.append(left, make("span", "", value));
    t.append(row);
  };
  for (const [state, name] of states) {
    if (state === "busy" && !fed.has(hovered)) line("Reading or waiting for input", percent(d.share.busy), "idle");
    else line(name, percent(d.share[state]), state);
  }
  if (s.replicas > 1) line("Replicas", count(s.replicas));
  line("In", `${count(s.in)} (${rate(d.inRate)}/s)`);
  line("Out", `${count(s.out)} (${rate(d.outRate)}/s)`);
  for (const [name, n] of [["Retries", s.retries], ["Failed", s.failed], ["Late", s.late], ["Ack failed", s.ackFailed], ["Limiter failed", s.limiterFailed]]) {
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

function update(data) {
  const next = JSON.stringify([data.steps.map(s => [s.key, s.replicas]), data.edges]);
  if (next !== shape) {
    samples = [];
    shape = next;
    draw(data);
  }
  // The process was started again if a number goes down
  const last = samples.at(-1);
  if (last && (data.now < last.now || data.steps.some((s, i) => s.in < last.steps[i].in || s.out < last.steps[i].out))) samples = [];
  samples.push(data);
  while (samples.length > 2 && data.now - samples[1].now >= span) samples.shift();
  now = compare(samples[0], data);

  const recent = samples.length > 1 ? compare(samples.at(-2), data) : now;
  const running = [...recent.values()].some(d => d.active > 0);
  const text = data.steps.length === 0 ? "No steps" : running ? "Running for " + time(data.uptime)
    : samples.length < 2 ? "Connecting…" : data.uptime > 0 ? "Stopped after " + time(data.uptime) : "Not started";
  state(running ? "running" : "", text);
  $("name").textContent = data.name;
  document.title = data.name;
  summary(data, running);

  data.steps.forEach(s => {
    const d = now.get(s.key), b = boxes.get(s.key);
    b.speed.textContent = rate(Math.max(d.inRate, d.outRate)) + "/s";
    b.bad.textContent = s.failed > 0 ? "⚠ " + count(s.failed) + " failed" : "";
    states.forEach(([state], i) => { b.parts[i].style.flex = d.active > 0 ? `${d.share[state]} 0 0` : state === "idle" ? "1" : "0"; });
    states.forEach(([state], i) => { b.parts[i].hidden = d.active > 0 ? d.share[state] < 0.005 : state !== "idle"; });
    b.box.setAttribute("aria-label", `${s.key}, ${rate(Math.max(d.inRate, d.outRate))} items per second, ` +
      states.map(([state, name]) => name + " " + percent(d.share[state])).join(", ") + (s.failed > 0 ? `, ${s.failed} failed` : ""));
  });
  table(data);
  if (hovered) tip();
}

function summary(data, running) {
  // The function of a first step also waits for its input, so being busy doesn't mean that it is slow
  let slowest = null;
  for (const d of now.values()) {
    d.work = d.share.busy + d.share.waiting;
    if (fed.has(d.step.key) && d.work >= 0.5 && (!slowest || d.work > slowest.work)) slowest = d;
  }
  if (!running) slowest = null;
  const known = samples.length > 1;
  boxes.forEach((b, key) => b.box.classList.toggle("slowest", slowest?.step.key === key));
  $("slowest").textContent = slowest ? slowest.step.key : known ? "None" : "–";
  $("slowest").title = slowest ? slowest.step.key : "";
  $("slowest-why").textContent = !known ? "Measuring…" : !running ? "The pipeline is not running"
    : !slowest ? "Every step has time left"
    : slowest.share.waiting > slowest.share.busy ? `${percent(slowest.share.waiting)} of the time waiting for a limit or a retry`
    : `${percent(slowest.share.busy)} busy` + (slowest.step.replicas > 1 ? ` with ${slowest.step.replicas} replicas` : ", with one replica");

  const targets = new Set(data.edges.map(e => e.to));
  const first = data.steps.filter(s => !targets.has(s.key));
  const sum = f => first.reduce((n, s) => n + f(s), 0);
  $("read").textContent = known ? rate(sum(s => now.get(s.key).outRate)) : "–";
  $("read-total").textContent = count(sum(s => s.out)) + " in total";

  const failed = data.steps.reduce((n, s) => n + s.failed, 0), retries = data.steps.reduce((n, s) => n + s.retries, 0);
  $("failed").textContent = (failed > 0 ? "⚠ " : "") + count(failed);
  const unsettled = data.steps.reduce((n, s) => n + s.ackFailed, 0);
  $("failed-note").textContent = count(retries) + (retries === 1 ? " retry" : " retries") + (unsettled > 0 ? `, ${count(unsettled)} acks failed` : "");

  const flight = data.steps.reduce((n, s) => n + s.inFlight, 0), oldest = Math.max(0, ...data.steps.map(s => s.oldest));
  if (flight > 0) $("flight-tile").hidden = false;
  $("flight").textContent = count(flight);
  $("flight-note").textContent = flight > 0 ? "oldest for " + time(oldest) : "nothing to acknowledge";
}

function table(data) {
  $("rows").replaceChildren(...data.steps.map(s => {
    const d = now.get(s.key), tr = make("tr");
    tr.append(make("td", "", s.key));
    const cell = (text, name = "") => tr.append(make("td", "n " + name, text));
    cell(s.replicas);
    cell(rate(d.inRate));
    cell(rate(d.outRate));
    cell(s.in.toLocaleString("en"));
    cell(s.out.toLocaleString("en"));
    for (const [state] of states) cell(percent(d.share[state]), d.share[state] === 0 ? "zero" : "");
    cell(s.retries.toLocaleString("en"), s.retries ? "" : "zero");
    for (const n of [s.failed, s.late, s.ackFailed, s.limiterFailed]) cell(n.toLocaleString("en"), n ? "bad" : "zero");
    cell(s.inFlight.toLocaleString("en"), s.inFlight ? "" : "zero");
    cell(s.inFlight ? time(s.oldest) : "–", s.inFlight ? "" : "zero");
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

addEventListener("scroll", () => { if (hovered) tip(); }, { passive: true, capture: true });
poll();
