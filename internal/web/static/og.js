// Shared helpers for the three pages: the Trace piece set (bundled SVGs in pieces/, no CDN)
// and the check marker. Loaded before each page's own script.
const OG = (() => {
  const KINDS = ["k", "q", "r", "b", "n", "p"];
  const NAME = { k: "king", q: "queen", r: "rook", b: "bishop", n: "knight", p: "pawn" };
  const COLOR = { w: "white", b: "black" };
  // <img> for one piece. color: "w" | "b"; kind: "k".."p". Decorative: the square or button carries the label.
  const img = (color, kind, cls) =>
    `<img class="${cls || "pimg"}" src="pieces/${color}${kind.toUpperCase()}.svg" alt="" width="100" height="100" draggable="false">`;
  // A piece from a FEN letter ("N" is a white knight, "n" a black one).
  const pc = (ch) => {
    const color = ch === ch.toUpperCase() ? "w" : "b", kind = ch.toLowerCase();
    return `<span class="pc ${color}" data-piece="${color}${kind}">${img(color, kind)}</span>`;
  };
  const label = (ch) => `${ch === ch.toUpperCase() ? "White" : "Black"} ${NAME[ch.toLowerCase()]}`;
  // The square of the king in check after `san` was played from a position whose fen is `fen` (the position after the move), or null.
  function checkSquare(fen, san) {
    if (!fen || !/[+#]$/.test(san || "")) return null;
    const king = fen.split(" ")[1] === "w" ? "K" : "k", rows = fen.split(" ")[0].split("/");
    for (let r = 0; r < 8; r++) {
      let f = 0;
      for (const ch of rows[r]) {
        if (/\d/.test(ch)) f += +ch;
        else { if (ch === king) return "abcdefgh"[f] + (8 - r); f++; }
      }
    }
    return null;
  }
  // Text tags on squares: words, not only colour.
  const tag = (word, pos) => `<span class="tag ${pos}">${word}</span>`;
  // The "Play the agent" tab. Playing the agent calls an AI model, so it is behind a login.
  // cfg is /api/config: live (logged in and human mode on here), live_locked (human mode is
  // here but this visitor has no passcode). A server with no human mode shows no tab.
  function playTab(el, cfg) {
    if (!el) return;
    if (cfg && cfg.live) { el.hidden = false; el.href = "live.html"; return; }
    if (cfg && cfg.live_locked) {
      el.hidden = false; el.href = "login.html";
      el.textContent = el.textContent.replace(/\s*\u{1F512}$/u, "") + " \u{1F512}";
      return;
    }
    el.hidden = true;
  }
  // The fixed-address links and the privacy note, the same on every public page.
  const LINKS = [
    ["The talk", "https://events.linuxfoundation.org/open-source-summit-japan/"],
    ["Code on GitHub", "https://github.com/sonalgaud12/Observability-Gambit"],
    ["Live status page", "https://gra.fan/ogpage"],
  ];
  function chrome() {
    const main = document.querySelector("main");
    if (main && !main.id) main.id = "main";
    if (main && !document.querySelector(".skip")) {
      const a = document.createElement("a");
      a.className = "skip"; a.href = "#" + main.id; a.textContent = "Skip to content";
      document.body.insertBefore(a, document.body.firstChild);
    }
    if (document.querySelector("footer.site")) return;
    const f = document.createElement("footer");
    f.className = "site";
    f.innerHTML = `<nav aria-label="Links">${LINKS.map(([t, u]) => `<a href="${u}" rel="noopener">${t}</a>`).join("")}</nav>
      <p>Observability Gambit · Open Source Summit Japan, 7 Dec 2026. Playing the AI needs a passcode from the owner; watching the recorded games and the tutorial do not.</p>
      <p class="privacy">Privacy: no cookies, no analytics. The web server keeps a short request log (IP address, page, browser), rotated automatically, to run and protect the site.</p>`;
    document.body.appendChild(f);
  }
  if (typeof document === "undefined") { /* loaded by a test, not a page */ }
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", chrome); else chrome();
  return { KINDS, NAME, COLOR, img, pc, label, checkSquare, tag, playTab, LINKS };
})();
