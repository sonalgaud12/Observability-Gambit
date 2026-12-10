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
  // A move in plain words, from its SAN and the position before it (fenBefore): "Knight moves to f3",
  // "Pawn on the d-file takes the knight on e5. Check.". Spells out captures (x, and which piece was taken),
  // check (+), mate (#), castling (O-O, O-O-O) and promotion (=Q). Returns "" when the text is not a move.
  function explainMove(san, fenBefore) {
    const t = String(san || "").trim();
    const tail = (/#$/.test(t) ? " Checkmate." : /\+$/.test(t) ? " Check." : "");
    if (/^(O-O-O|0-0-0)[+#]?$/.test(t)) return "Castles queenside: the king moves two squares toward the a-file rook, and the rook jumps to the other side of it." + tail;
    if (/^(O-O|0-0)[+#]?$/.test(t)) return "Castles kingside: the king moves two squares toward the h-file rook, and the rook jumps to the other side of it." + tail;
    const m = t.match(/^([KQRBN])?([a-h])?([1-8])?(x)?([a-h][1-8])(?:=([QRBN]))?[+#]?$/);
    if (!m) return "";
    const [, p, ff, fr, x, to, promo] = m;
    const mover = p ? NAME[p.toLowerCase()] : "pawn";
    const cap = (s) => s[0].toUpperCase() + s.slice(1);
    // Which piece stood on the target square (nothing there but "x" on a pawn move is en passant).
    let taken = "";
    if (x && fenBefore) {
      const rows = fenBefore.split(" ")[0].split("/");
      const file = "abcdefgh".indexOf(to[0]), row = 8 - Number(to[1]);
      let f = 0, ch = "";
      for (const c of rows[row] || "") { if (/\d/.test(c)) f += +c; else { if (f === file) ch = c; f++; } }
      taken = ch ? NAME[ch.toLowerCase()] : (mover === "pawn" ? "pawn" : "");
    }
    const from = ff && fr ? ` from ${ff}${fr}` : ff ? ` on the ${ff}-file` : fr ? ` on rank ${fr}` : "";
    let s;
    if (x) s = `${cap(mover)}${mover === "pawn" && ff ? ` on the ${ff}-file` : from} takes ${taken ? `the ${taken} on ${to}` : to}`;
    else s = `${cap(mover)}${from} moves to ${to}`;
    if (x && mover === "pawn" && fenBefore) {
      const rows = fenBefore.split(" ")[0].split("/");
      const file = "abcdefgh".indexOf(to[0]), row = 8 - Number(to[1]);
      let f = 0, occ = false;
      for (const c of rows[row] || "") { if (/\d/.test(c)) f += +c; else { if (f === file) occ = true; f++; } }
      if (!occ) s += " (en passant)";
    }
    if (promo) s += ` and promotes to a ${NAME[promo.toLowerCase()]}`;
    return s + "." + tail;
  }
  // Text tags on squares: words, not only colour.
  const tag = (word, pos) => `<span class="tag ${pos}">${word}</span>`;
  // The "Play the agent" tab. Playing the agent calls an AI model, so it may be behind a login.
  // cfg is /api/config: live (this visitor may play here: logged in, or the server lets anyone
  // play), live_locked (human mode is here but this visitor has no passcode). A server with no
  // human mode shows no tab.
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
    ["Slides", "https://gra.fan/gambitslides"],
  ];
  // The owners' status page is for the two owners: the live game page offers it only to a
  // visitor logged in with a passcode (ownerLinks), not to everyone who may play.
  const OWNER_LINKS = [["Live status page", "https://gra.fan/ogpage"]];
  function ownerLinks(cfg) {
    const nav = document.querySelector("footer.site nav");
    if (!nav || !(cfg && cfg.auth && cfg.auth.user) || nav.querySelector("[data-owner]")) return;
    for (const [t, u] of OWNER_LINKS) {
      const a = document.createElement("a");
      a.href = u; a.rel = "noopener"; a.textContent = t; a.dataset.owner = "";
      nav.appendChild(a);
    }
  }
  function chrome() {
    const main = document.querySelector("main");
    if (main && !main.id) main.id = "main";
    if (main && !document.querySelector(".skip-link")) {
      const a = document.createElement("a");
      a.className = "skip-link"; a.href = "#" + main.id; a.textContent = "Skip to content";
      document.body.insertBefore(a, document.body.firstChild);
    }
    if (document.querySelector("footer.site")) return;
    const f = document.createElement("footer");
    f.className = "site";
    f.innerHTML = `<nav aria-label="Links">${LINKS.map(([t, u]) => `<a href="${u}" rel="noopener">${t}</a>`).join("")}</nav>
      <p>Observability Gambit · Open Source Summit Japan, 7 Dec 2026 · Games against the AI are limited each day; the recorded games and tutorial are open to all.</p>`;
    document.body.appendChild(f);
  }
  // ---- evaluation bar: White's evaluation -> bar split and label ----
  // White's share of the bar, 0..1. Centipawns go through the same logistic win-chance curve the
  // grader uses (clamped at ±1000 cp), so +0.5 nudges the bar and +5 nearly fills it. A forced
  // mate fills it completely. With no evaluation yet the bar sits at 50%.
  function evalShare(cp, mate) {
    if (mate) return mate > 0 ? 1 : 0;
    if (cp == null || isNaN(cp)) return 0.5;
    if (Math.abs(cp) >= 9000) return cp > 0 ? 1 : 0; // checkmate on the board (mate 0)
    const c = Math.max(-1000, Math.min(1000, cp));
    return 1 / (1 + Math.exp(-0.00368208 * c)); // == (winningChances + 1) / 2
  }
  // The small number: +1.2, -0.8, M3, -M2, and 1-0 / 0-1 once the game is checkmate.
  function evalLabel(cp, mate) {
    if (mate === 0 && cp != null && Math.abs(cp) >= 9000) return cp > 0 ? "1-0" : "0-1";
    if (mate) return (mate < 0 ? "-M" : "M") + Math.abs(mate);
    if (cp == null || isNaN(cp)) return "0.0";
    const v = Math.round(Math.abs(cp)) / 100;
    return (cp > 0 && v >= 0.05 ? "+" : cp < 0 && v >= 0.05 ? "-" : "") + v.toFixed(1);
  }
  // ---- live page: one move list, and the "last move" strip ----
  // Plies (one half-move each, numbered from 1 = White's first move) paired by move number:
  // [{n:1, white:ply, black:ply|null}, ...]. A ply is placed by its number, not by its position in the list,
  // so a game where the person plays Black (the AI opens) still pairs "1. e4 e5". A lone Black ply
  // (a list that starts mid-game) gets white: null.
  function pairMoves(plies) {
    const rows = [], byN = {};
    for (const p of plies || []) {
      const n = Math.ceil(p.ply / 2);
      let row = byN[n];
      if (!row) { row = byN[n] = { n, white: null, black: null }; rows.push(row); }
      row[p.ply % 2 === 1 ? "white" : "black"] = p;
    }
    return rows;
  }
  // The last 4 hex characters of a trace id, lower case, behind an ellipsis: "…9e7f". "" when there is no usable id
  // (a short or non-hex value), so the strip can leave the field out.
  function traceSuffix(id) {
    const s = String(id == null ? "" : id).trim().toLowerCase();
    return /^[0-9a-f]{4,}$/.test(s) ? "…" + s.slice(-4) : "";
  }
  // Think time as the slides show it: "3.0 s". "" when unknown.
  function thinkTime(ms) {
    return Number.isFinite(ms) && ms >= 0 ? (ms / 1000).toFixed(1) + " s" : "";
  }
  // The fields of the "last move" strip, in order: [{k: kind, t: text}]. Input: you (SAN of your latest move or ""),
  // ai (SAN of the AI's reply or ""), thinking (the AI is working on it), grade (class name or "" while grading),
  // ms (think time so far / total), trace (full trace id or ""). Fields that do not exist yet are left out, so a
  // Stockfish game (no model, but still a trace id) and a game before the first move both read sensibly.
  function stripParts(o) {
    const out = [];
    if (o.you) out.push({ k: "you", t: "You: " + o.you });
    if (o.thinking) out.push({ k: "ai", t: "AI thinking…" });
    else if (o.ai) out.push({ k: "ai", t: "AI: " + o.ai });
    if (o.ai && !o.thinking) out.push({ k: "grade", t: o.grade ? String(o.grade).toUpperCase() : "GRADING…", g: o.grade || "" });
    const tt = thinkTime(o.ms);
    if (tt && (o.ai || o.thinking)) out.push({ k: "time", t: tt });
    const ts = traceSuffix(o.trace);
    if (ts && (o.ai || o.thinking)) out.push({ k: "trace", t: "trace " + ts });
    return out;
  }
  // ---- live page: full-board layout (about half a screen wide) ----
  // Whether the full-board layout is on. ?compact=1 forces it, ?compact=0 forbids it; otherwise it follows the window
  // width: about half of a 1920 px screen, 800 to 1100 px. Below 800 the page stacks as it does on a phone.
  function compactMode(param, width) {
    if (param === "1") return true;
    if (param === "0") return false;
    return width >= 800 && width <= 1100;
  }
  // Board-only embed mode, for an iframe (a Grafana Video panel): ?embed=board shows the board, the state line and the
  // game controls and nothing else. Any other value, or none, is the normal page. The embed never uses the drawer
  // layout, so compact is off whatever ?compact says. Returns {embed, compact}.
  function layoutMode(compactParam, embedParam, width) {
    const embed = embedParam === "board";
    return { embed, compact: !embed && compactMode(compactParam, width) };
  }
  // The AI's move as an arrow on an 8 x 8 board (one unit per square, the top left corner of the board is 0,0).
  // uci is "e2e4"; flipped is true when the board is shown from Black's side. Returns {points} for one SVG polygon
  // (shaft and head in a single outline, tip just inside the landing square), or null when uci is not a move.
  function arrowShape(uci, flipped) {
    const m = /^([a-h])([1-8])([a-h])([1-8])/.exec(String(uci || ""));
    if (!m) return null;
    const c = (f, r) => flipped ? [7 - "abcdefgh".indexOf(f) + 0.5, +r - 1 + 0.5] : ["abcdefgh".indexOf(f) + 0.5, 8 - +r + 0.5];
    const [x1, y1] = c(m[1], m[2]), [x2, y2] = c(m[3], m[4]);
    const len = Math.hypot(x2 - x1, y2 - y1);
    if (!len) return null;
    const dx = (x2 - x1) / len, dy = (y2 - y1) / len, px = -dy, py = dx;
    const SHAFT = 0.085, HEAD_W = 0.27, HEAD_LEN = 0.46;
    const tip = [x2 - dx * 0.1, y2 - dy * 0.1], start = [x1 + dx * 0.22, y1 + dy * 0.22];
    const base = [tip[0] - dx * HEAD_LEN, tip[1] - dy * HEAD_LEN];
    const at = (o, k, w) => [o[0] + px * k * w, o[1] + py * k * w];
    const pts = [at(start, 1, SHAFT), at(base, 1, SHAFT), at(base, 1, HEAD_W), tip, at(base, -1, HEAD_W), at(base, -1, SHAFT), at(start, -1, SHAFT)];
    return { points: pts.map(p => p[0].toFixed(3) + "," + p[1].toFixed(3)).join(" "), tip, start };
  }
  // Is the point (x, y) inside rect (anything with left, right, top, bottom), give or take pad pixels? The floating
  // last-move strip fades while the pointer is over it, so it never hides a square you want to click.
  function nearRect(x, y, rect, pad) {
    const p = pad || 0;
    return !!rect && x >= rect.left - p && x <= rect.right + p && y >= rect.top - p && y <= rect.bottom + p;
  }
  if (typeof document === "undefined") { /* loaded by a test, not a page */ }
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", chrome); else chrome();
  return { KINDS, NAME, COLOR, img, pc, label, checkSquare, explainMove, tag, playTab, ownerLinks, LINKS, evalShare, evalLabel, pairMoves, traceSuffix, thinkTime, stripParts, compactMode, layoutMode, arrowShape, nearRect };
})();
