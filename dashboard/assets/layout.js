"use strict";

// Sizes in pixels
const width = 190, height = 74, gapX = 28, gapY = 52;
const aside = 40; // how far from the middle of a box the edges that go up are

// layout places the steps in rows, each one below the ones it gets items from, and finds a way for each edge.
//
// It returns the boxes by key, with the middle of their upper side, and the lines. A line is a list of points. Between two rows it is
// a curve, and beside the boxes of a row it goes straight down.
function layout(steps, edges) {
  const nodes = new Map(steps.map(s => [s.key, { key: s.key, row: 0, w: width, up: [], down: [] }]));
  const loops = edges.filter(e => e.from === e.to);
  const back = goesBack(steps, edges);
  // For the rows, an edge that goes back up is turned around
  const ways = edges.filter(e => e.from !== e.to).map(edge => {
    const up = back.has(edge);
    return { edge, up, first: nodes.get(up ? edge.to : edge.from), last: nodes.get(up ? edge.from : edge.to) };
  });
  setRows(nodes, ways);

  const rows = [];
  const put = n => (rows[n.row] ??= []).push(n);
  nodes.forEach(put);
  for (const way of ways) {
    // An edge that skips a row gets a narrow place in it, so that it doesn't run through a box
    way.via = [way.first];
    for (let row = way.first.row + 1; row < way.last.row; row++) {
      const n = { row, w: 16, up: [], down: [] };
      put(n);
      way.via.push(n);
    }
    way.via.push(way.last);
    for (let i = 1; i < way.via.length; i++) {
      way.via[i - 1].down.push(way.via[i]);
      way.via[i].up.push(way.via[i - 1]);
    }
  }
  setOrder(rows);
  setPlaces(rows);

  const all = rows.flat();
  const min = Math.min(...all.map(n => n.x - n.w / 2)), max = Math.max(...all.map(n => n.x + n.w / 2));
  for (const n of all) { n.x -= min; n.y = n.row * (height + gapY); }

  const lines = ways.map(({ edge, up, via }) => {
    const side = up ? aside : 0;
    const points = [];
    via.forEach((n, i) => {
      const x = n.key === undefined ? n.x : n.x + side;
      if (i > 0) points.push([x, n.y]);
      if (i < via.length - 1) points.push([x, n.y + height]);
    });
    return { edge, up, points };
  });
  return { nodes, lines, loops: loops.map(edge => ({ edge, node: nodes.get(edge.from) })), width: max - min + (loops.length ? gapX : 0), height: rows.length * (height + gapY) - gapY };
}

// goesBack returns the edges that close a cycle. In a cycle, an edge goes back if it doesn't lead further away from the first steps.
// So steps that do the same, such as workers that share the data, stay beside each other.
function goesBack(steps, edges) {
  const out = new Map(steps.map(s => [s.key, []])), fed = new Set();
  for (const e of edges) {
    if (e.from === e.to) continue;
    out.get(e.from).push(e.to);
    fed.add(e.to);
  }
  // reach adds everything that can be reached to found, with the number of edges to get there
  const reach = (keys, found) => {
    const queue = keys.filter(k => !found.has(k));
    for (const k of queue) found.set(k, 0);
    for (const k of queue) {
      for (const to of out.get(k)) {
        if (!found.has(to)) { found.set(to, found.get(k) + 1); queue.push(to); }
      }
    }
    return found;
  };
  const far = reach(steps.map(s => s.key).filter(k => !fed.has(k)), new Map());
  for (const s of steps) reach([s.key], far); // cycles that no other step leads to
  const after = new Map();
  const leads = (from, to) => {
    if (!after.has(from)) after.set(from, reach([from], new Map()));
    return after.get(from).has(to);
  };
  // If both are equally far, their order decides. Otherwise, the edges that were turned around could make a cycle again
  const place = new Map(steps.map((s, i) => [s.key, i]));
  const further = (a, b) => far.get(a) - far.get(b) || place.get(a) - place.get(b);
  return new Set(edges.filter(e => e.from !== e.to && further(e.to, e.from) < 0 && leads(e.to, e.from)));
}

function setRows(nodes, ways) {
  const waiting = new Map([...nodes.values()].map(n => [n, 0])), next = new Map([...nodes.values()].map(n => [n, []]));
  for (const { first, last } of ways) {
    waiting.set(last, waiting.get(last) + 1);
    next.get(first).push(last);
  }
  const ready = [...nodes.values()].filter(n => waiting.get(n) === 0);
  for (const n of ready) {
    for (const m of next.get(n)) {
      m.row = Math.max(m.row, n.row + 1);
      waiting.set(m, waiting.get(m) - 1);
      if (waiting.get(m) === 0) ready.push(m);
    }
  }
}

const mean = (list, f) => list.reduce((sum, n) => sum + f(n), 0) / list.length;

// setOrder sorts each row so that few lines cross.
function setOrder(rows) {
  const place = row => row.forEach((n, i) => { n.at = i; });
  rows.forEach(place);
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
  order.forEach((row, i) => { rows[i] = row; place(row); });
}

// setPlaces moves each one towards the middle of its neighbours, as far as the others in its row allow.
function setPlaces(rows) {
  for (const row of rows) {
    let x = 0;
    for (const n of row) { n.x = x + n.w / 2; x += n.w + gapX; }
    for (const n of row) n.x -= (x - gapX) / 2;
  }
  for (let round = 0; round < 31; round++) {
    for (const row of round % 2 ? [...rows].reverse() : rows) {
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
}

if (typeof module !== "undefined") module.exports = { layout, width, height, gapX, gapY }; // for the tests
