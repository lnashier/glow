// Tests of the drawing. Run them with any version of Node.js since 16: node dashboard/layout.test.js
"use strict";

const { performance } = require("node:perf_hooks");
const assert = require("node:assert/strict");
const { layout, width, height, gapX } = require("./assets/layout.js");

let passed = 0;
function test(name, f) {
  try {
    f();
    passed++;
  } catch (e) {
    console.error(`FAIL ${name}: ${e.stack}`);
    process.exitCode = 1;
  }
}

// graph makes steps and edges of text like "a b, b c". A single name is a step without edges.
function graph(text) {
  const keys = new Set(), edges = [];
  for (const part of text.split(",").map(s => s.trim()).filter(Boolean)) {
    const [from, to] = part.split(" ");
    keys.add(from);
    if (to) { keys.add(to); edges.push({ from, to }); }
  }
  return [[...keys].map(key => ({ key })), edges];
}

const graphs = {
  "one step": "a",
  "a line": "a b, b c, c d",
  "ingest": "receive limit, limit decode, decode price, price batch, batch store, price later, later unpriced, store unstored, " +
    "limit exhausted, decode malformed, price no-account, no-account closed, exhausted rejected, malformed rejected, closed rejected, rejected reject",
  "long edges": "a b, b c, c d, d e, a e, a d, b e",
  "two parts": "a b, c d, d e",
  "shared data": "in w1, in w2, in w3, w1 out, w2 out, w3 out",
  "crossing on purpose": "a y, a z, b x, b z, c x, c y",
  "ping-pong": "a b, b a",
  "ping-pong with a seed": "s a, a b, b a",
  "a cycle without a seed": "a b, b c, c a",
  "a crawler": "start fetch, fetch parse, parse follow, follow fetch, parse index, parse retry, retry retry",
  "workers in a cycle": "start w1, start w2, start w3, w1 parse, w2 parse, w3 parse, parse follow, parse index, follow w1, follow w2, follow w3",
  "a step linked to itself": "a a",
  "a cycle in a cycle": "s a, a b, b c, c b, c d, d a, d e",
  "the same steps both ways, twice": "s a, a b, b a, b c, c b, c a",
};

// Some made at random, but always the same ones
let seed = 7;
const random = n => (seed = (seed * 48271) % 2147483647) % n;
for (let i = 0; i < 1000; i++) {
  const n = 2 + random(14), edges = new Set();
  for (let j = 0; j < n + random(n); j++) edges.add(`n${random(n)} n${random(n)}`);
  graphs[`random ${i}`] = [...edges].join(", ");
}

// curve returns points on the line between two rows, as dashboard.js draws it.
function curve([x1, y1], [x2, y2]) {
  const all = [], middle = (y1 + y2) / 2;
  for (let t = 0; t <= 1; t += 0.05) {
    const u = 1 - t, a = u * u * u, b = 3 * u * u * t, c = 3 * u * t * t, d = t * t * t;
    all.push([a * x1 + b * x1 + c * x2 + d * x2, a * y1 + b * middle + c * middle + d * y2]);
  }
  return all;
}

for (const [name, text] of Object.entries(graphs)) {
  test(name, () => {
    const [steps, edges] = graph(text);
    const l = layout(steps, edges);
    const boxes = [...l.nodes.values()];
    assert.equal(boxes.length, steps.length);
    assert.equal(l.lines.length + l.loops.length, edges.length);

    for (const b of boxes) {
      assert.ok(b.x - width / 2 >= -0.01 && b.x + width / 2 <= l.width + 0.01 && b.y >= 0 && b.y + height <= l.height + 0.01, `${b.key} is outside`);
      for (const o of boxes) {
        if (o !== b && o.y === b.y) assert.ok(Math.abs(o.x - b.x) >= width + gapX - 0.01, `${b.key} and ${o.key} overlap`);
      }
    }

    const inside = ([x, y]) => boxes.find(b => x > b.x - width / 2 && x < b.x + width / 2 && y > b.y + 0.01 && y < b.y + height - 0.01);
    for (const { edge, up, points } of l.lines) {
      const a = l.nodes.get(up ? edge.to : edge.from), b = l.nodes.get(up ? edge.from : edge.to);
      assert.ok(a.y < b.y, `${edge.from}-${edge.to} doesn't go to another row`);
      assert.equal(points.length % 2, 0);
      assert.equal(points[0][1], a.y + height);
      assert.equal(points.at(-1)[1], b.y);
      assert.ok(Math.abs(points[0][0] - a.x) < width / 2 && Math.abs(points.at(-1)[0] - b.x) < width / 2, "it doesn't touch its box");
      for (let i = 1; i < points.length; i++) {
        const part = i % 2 ? curve(points[i - 1], points[i]) : [points[i - 1], [points[i][0], (points[i - 1][1] + points[i][1]) / 2], points[i]];
        for (const p of part) assert.equal(inside(p)?.key, undefined, `${edge.from}-${edge.to} runs through a box`);
      }
    }
    // An edge and the one that goes back must not lie on each other
    const seen = new Set();
    for (const { points } of l.lines) {
      const key = JSON.stringify(points.map(p => p.map(Math.round)));
      assert.ok(!seen.has(key), "two lines are the same");
      seen.add(key);
    }
  });
}

test("steps come after the ones they depend on", () => {
  const l = layout(...graph(graphs.ingest));
  for (const { edge, up } of l.lines) {
    assert.ok(!up);
    assert.ok(l.nodes.get(edge.from).y < l.nodes.get(edge.to).y);
  }
});

test("only the edge that closes the cycle goes up", () => {
  const l = layout(...graph(graphs["a crawler"]));
  assert.deepEqual(l.lines.filter(e => e.up).map(e => e.edge), [{ from: "follow", to: "fetch" }]);
  assert.deepEqual(l.loops.map(e => e.edge), [{ from: "retry", to: "retry" }]);
});

test("workers that share the data are in one row", () => {
  const l = layout(...graph(graphs["workers in a cycle"]));
  const row = key => l.nodes.get(key).y;
  assert.equal(row("w1"), row("w2"));
  assert.equal(row("w1"), row("w3"));
  assert.ok(row("start") < row("w1") && row("w1") < row("parse") && row("parse") < row("follow"));
  assert.deepEqual(new Set(l.lines.filter(e => e.up).map(e => e.edge.from)), new Set(["follow"]));
});

test("the largest drawing is fast", () => {
  const layer = p => Array.from({ length: 33 }, (_, i) => p + i);
  const [a, b, c] = ["a", "b", "c"].map(layer), all = [];
  for (const [x, y] of [[a, b], [b, c]]) for (const f of x) for (const t of y) if (all.length < 1000) all.push(`${f} ${t}`);
  const begin = performance.now();
  layout(...graph(all.join(", ")));
  assert.ok(performance.now() - begin < 1000, "it takes too long");
});

console.log(`${passed} tests passed`);
