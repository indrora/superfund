// Superfund's only script: two small web components. Every page works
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

customElements.define("sf-time", SfTime);
customElements.define("sf-copy", SfCopy);
