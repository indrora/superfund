// Checks <sf-graph> (static/app.js) without a browser: run by TestGraphJS
// (graphjs_test.go) as `node --test`. graph_rows.golden is written by the
// Go side (TestGraphGolden): one encoded row per line for a small history.
// Each row is drawn with a stand-in DOM and compared with graph_svg.golden,
// and the fragments are checked to join up row to row.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";

const here = new URL(".", import.meta.url);

// Just enough DOM for the components to load and SfGraph to draw.
class FakeNode {
  constructor(tag = "sf-graph") { // no tag: the custom element itself
    this.tag = tag;
    this.attrs = [];
    this.props = [];
    this.children = [];
    this.style = { setProperty: (k, v) => this.props.push(`${k}: ${v}`) };
  }
  get firstChild() { return this.children[0] ?? null; }
  setAttribute(k, v) { this.attrs.push(`${k}="${v}"`); }
  append(c) { this.children.push(c); }
  markup() {
    const style = this.props.length ? ` [${this.props.join("; ")}]` : "";
    const open = [this.tag, ...this.attrs].join(" ") + style;
    return `<${open}>${this.children.map((c) => c.markup()).join("")}</${this.tag}>`;
  }
}
const defined = {};
globalThis.HTMLElement = FakeNode;
globalThis.customElements = { define: (name, cls) => (defined[name] = cls) };
globalThis.document = { createElementNS: (_ns, tag) => new FakeNode(tag) };
const { parseGraph, graphUses } = await import(new URL("../static/app.js", here));

function draw(g) {
  const el = new defined["sf-graph"]();
  el.dataset = { g };
  el.connectedCallback();
  return el.markup();
}

const rows = readFileSync(new URL("graph_rows.golden", here), "utf8").split(/\r?\n/).filter(Boolean);

test("documented example", () => {
  const row = parseGraph("1.2m i1.2 o1.2 o2.5 p0.0");
  assert.deepEqual(row, {
    lane: 1, color: 2, merge: true, stub: false,
    i: [{ lane: 1, color: 2 }], o: [{ lane: 1, color: 2 }, { lane: 2, color: 5 }], p: [{ lane: 0, color: 0 }],
  });
  assert.deepEqual(graphUses(row), [
    { frag: "gf-v", x: 0, d: 1, color: 0 },
    { frag: "gf-in", x: 1, d: 1, color: 2 },
    { frag: "gf-out", x: 1, d: 1, color: 2 },
    { frag: "gf-cout", x: 1, d: 1, color: 5 },
    { frag: "gf-merge", x: 1, d: 1, color: 2 },
  ]);
  // A line into the node from another lane (an extended index joining an
  // old row) curves from its own lane to the node's.
  assert.deepEqual(graphUses(parseGraph("2.1 i0.3 o2.1")), [
    { frag: "gf-cin", x: 0, d: 2, color: 3 },
    { frag: "gf-out", x: 2, d: 1, color: 1 },
    { frag: "gf-node", x: 2, d: 1, color: 1 },
  ]);
  assert.match(draw("2.1 i0.3 o2.1"), /^<sf-graph \[--w: 3\]>/);
});

test("bad input draws nothing", () => {
  for (const g of [undefined, "", "x", "1", "a.b i1.0"]) assert.equal(parseGraph(g), null, String(g));
  assert.equal(draw("junk"), "<sf-graph></sf-graph>");
  assert.equal(parseGraph("0.0 q1.0 i0.0").i.length, 1); // unknown tokens are skipped
});

test("every fragment used is defined in commits.html", () => {
  const tmpl = readFileSync(new URL("../templates/commits.html", here), "utf8");
  const defs = new Set([...tmpl.matchAll(/id="(gf-[a-z]+)"/g)].map((m) => m[1]));
  for (const g of rows) for (const u of graphUses(parseGraph(g))) assert.ok(defs.has(u.frag), u.frag);
});

test("rows join up and curves end at the node", () => {
  const ends = (g) => {
    const row = parseGraph(g);
    const top = [], bottom = [];
    let segs = 0;
    for (const u of graphUses(row)) {
      if (u.frag === "gf-v") { top.push(u.x); bottom.push(u.x); }
      if (u.frag === "gf-in") top.push(u.x);
      if (u.frag === "gf-cin") { top.push(u.x); assert.equal(u.x + u.d, row.lane, g); }
      if (u.frag === "gf-out") bottom.push(u.x);
      if (u.frag === "gf-cout") { bottom.push(u.x + u.d); assert.equal(u.x, row.lane, g); }
      if (/^gf-(v|in|cin|out|cout)$/.test(u.frag)) segs++;
    }
    assert.equal(segs, row.i.length + row.o.length + row.p.length, g);
    const set = (xs) => [...new Set(xs)].sort((a, b) => a - b);
    return { top: set(top), bottom: set(bottom) };
  };
  assert.ok(rows.length > 10);
  assert.deepEqual(ends(rows[0]).top, []);
  for (let i = 0; i + 1 < rows.length; i++) assert.deepEqual(ends(rows[i]).bottom, ends(rows[i + 1]).top, `rows ${i}→${i + 1}`);
  assert.deepEqual(ends(rows.at(-1)).bottom, []);
});

test("drawn markup matches graph_svg.golden", () => {
  const got = rows.map(draw);
  if (process.env.UPDATE_GOLDEN) {
    // Regenerate after a deliberate change, then review the diff.
    writeFileSync(new URL("graph_svg.golden", here), got.join("\n") + "\n");
    return;
  }
  const want = readFileSync(new URL("graph_svg.golden", here), "utf8").split(/\r?\n/).filter(Boolean);
  assert.deepEqual(got, want);
});
