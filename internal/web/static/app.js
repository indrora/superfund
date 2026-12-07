// Superfund's only script: three small web components. Every page works
// without them; they just make things a little nicer.

// <sf-time datetime="ISO-8601">absolute fallback</sf-time>
// Shows a relative time ("3 days ago"), keeping the absolute one as a tooltip.
class SfTime extends HTMLElement {
  static #fmt = new Intl.RelativeTimeFormat(undefined, { numeric: "auto" });
  static #units = [
    ["year", 365 * 24 * 3600],
    ["month", 30 * 24 * 3600],
    ["week", 7 * 24 * 3600],
    ["day", 24 * 3600],
    ["hour", 3600],
    ["minute", 60],
  ];

  connectedCallback() {
    const iso = this.getAttribute("datetime");
    const when = iso ? new Date(iso) : null;
    if (!when || Number.isNaN(when.getTime())) return; // keep the fallback text
    this.title = when.toLocaleString();
    const secs = (when.getTime() - Date.now()) / 1000;
    for (const [unit, size] of SfTime.#units) {
      if (Math.abs(secs) >= size) {
        this.textContent = SfTime.#fmt.format(Math.round(secs / size), unit);
        return;
      }
    }
    this.textContent = "just now";
  }
}

// <sf-copy><input readonly value="..."></sf-copy>
// Adds a "Copy" button next to the input.
class SfCopy extends HTMLElement {
  connectedCallback() {
    const input = this.querySelector("input");
    if (!input || this.querySelector("button")) return;
    input.addEventListener("focus", () => input.select());
    if (!navigator.clipboard) return; // insecure context: select-on-focus only
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "button small";
    btn.textContent = "Copy";
    btn.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(input.value);
        btn.textContent = "Copied";
      } catch {
        input.select();
        btn.textContent = "Press Ctrl+C";
      }
      setTimeout(() => (btn.textContent = "Copy"), 1500);
    });
    this.append(btn);
  }
}

// <sf-graph data-g="..."></sf-graph>
// Draws one row of the commit graph (graph.go) from its compact encoding:
// a node token "lane.color" (+ "m" for a merge, "s" for a clock-skew stub),
// then segments "iL.C" (top edge at lane L into the node), "oL.C" (node to
// the bottom edge at lane L) and "pL.C" (straight through lane L). Example:
// "1.2m i1.2 o1.2 o2.5 p0.0".
//
// Each row becomes an <svg> of <use> elements pointing at the fragments
// defined once in the commits page (#gf-…). The script only picks fragments
// and sets custom properties (--x lane, --d lane delta); style.css turns
// those into transforms, so geometry stays in one place and the CSP needs no
// inline styles.
export function parseGraph(s) {
  const toks = String(s ?? "").trim().split(/\s+/);
  const node = /^(\d{1,4})\.(\d)(m?)(s?)$/.exec(toks[0]);
  if (!node) return null;
  const row = { lane: +node[1], color: +node[2], merge: !!node[3], stub: !!node[4], i: [], o: [], p: [] };
  for (const t of toks.slice(1)) {
    const m = /^([iop])(\d{1,4})\.(\d)$/.exec(t);
    if (m) row[m[1]].push({ lane: +m[2], color: +m[3] }); // unknown tokens are skipped
  }
  return row;
}

// graphUses lists what draws a row: fragment id, lane (--x), lane delta
// (--d: the width a curve spans, negative to the left) and color. The node
// comes last so it sits on top of its lines.
export function graphUses(row) {
  const use = (frag, x, d, color) => ({ frag, x, d, color });
  const out = row.p.map((s) => use("gf-v", s.lane, 1, s.color));
  for (const s of row.i)
    out.push(s.lane === row.lane ? use("gf-in", s.lane, 1, s.color) : use("gf-cin", s.lane, row.lane - s.lane, s.color));
  for (const s of row.o)
    out.push(s.lane === row.lane ? use("gf-out", row.lane, 1, s.color) : use("gf-cout", row.lane, s.lane - row.lane, s.color));
  if (row.stub) out.push(use("gf-stub", row.lane, 1, row.color));
  out.push(use(row.merge ? "gf-merge" : "gf-node", row.lane, 1, row.color));
  return out;
}

class SfGraph extends HTMLElement {
  connectedCallback() {
    const row = this.firstChild ? null : parseGraph(this.dataset.g);
    if (!row) return; // already drawn, or nothing to draw: the row still lists its commit
    const ns = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(ns, "svg");
    svg.setAttribute("aria-hidden", "true");
    svg.setAttribute("focusable", "false");
    let lanes = row.lane + 1;
    for (const u of graphUses(row)) {
      const el = document.createElementNS(ns, "use");
      el.setAttribute("href", "#" + u.frag);
      el.setAttribute("class", `g${u.color} ${u.frag}`);
      el.style.setProperty("--x", u.x);
      el.style.setProperty("--d", u.d);
      svg.append(el);
      lanes = Math.max(lanes, u.x + 1, u.frag.startsWith("gf-c") ? u.x + u.d + 1 : 0); // curves reach x + d
    }
    this.style.setProperty("--w", lanes);
    this.append(svg);
  }
}

customElements.define("sf-time", SfTime);
customElements.define("sf-copy", SfCopy);
customElements.define("sf-graph", SfGraph);
