// Run by `go test ./internal/web` (TestTutorialJS), or directly: node --test internal/web/jstest/live.test.mjs
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

globalThis.OG = new Function(readFileSync(new URL("../static/og.js", import.meta.url), "utf8") + "; return OG;")();

test("pairMoves: pairs by move number", () => {
  const p = (ply, san) => ({ ply, san });
  const rows = OG.pairMoves([p(1, "Nf3"), p(2, "d5"), p(3, "g3")]);
  assert.equal(rows.length, 2);
  assert.deepEqual(rows.map(r => [r.n, r.white && r.white.san, r.black && r.black.san]), [[1, "Nf3", "d5"], [2, "g3", null]]);
  assert.deepEqual(OG.pairMoves([]), []);
  assert.deepEqual(OG.pairMoves(null), []);
});

test("pairMoves: a list that starts with Black's move still pairs by number", () => {
  const rows = OG.pairMoves([{ ply: 2, san: "e5" }, { ply: 3, san: "Nf3" }, { ply: 4, san: "Nc6" }]);
  assert.deepEqual(rows.map(r => [r.n, r.white && r.white.san, r.black && r.black.san]), [[1, null, "e5"], [2, "Nf3", "Nc6"]]);
});

test("traceSuffix: last four hex characters, lower case, behind an ellipsis", () => {
  assert.equal(OG.traceSuffix("4bf92f3577b34da6a3ce929d0e0e9E7F"), "…9e7f");
  assert.equal(OG.traceSuffix("  ABCD  "), "…abcd");
  assert.equal(OG.traceSuffix("12345"), "…2345");
});

test("traceSuffix: nothing usable gives an empty string", () => {
  for (const v of ["", null, undefined, "abc", "not-a-trace-id", "zzzz9e7f"]) assert.equal(OG.traceSuffix(v), "", String(v));
});

test("thinkTime: one decimal and a space before the unit", () => {
  assert.equal(OG.thinkTime(3000), "3.0 s");
  assert.equal(OG.thinkTime(2949), "2.9 s");
  assert.equal(OG.thinkTime(0), "0.0 s");
  assert.equal(OG.thinkTime(undefined), "");
  assert.equal(OG.thinkTime(NaN), "");
});

const text = (o) => OG.stripParts(o).map(x => x.t).join(" · ");

test("stripParts: the demo line", () => {
  assert.equal(text({ you: "Nf3", ai: "d5", grade: "good", ms: 3000, trace: "aaaa0000bbbb9e7f" }),
    "You: Nf3 · AI: d5 · GOOD · 3.0 s · trace …9e7f");
});

test("stripParts: before the grade arrives, and while the AI thinks", () => {
  assert.equal(text({ you: "Nf3", ai: "d5", grade: "", ms: 3000, trace: "ab12" }), "You: Nf3 · AI: d5 · GRADING… · 3.0 s · trace …ab12");
  assert.equal(text({ you: "Nf3", thinking: true, ms: 1200, trace: "ab12" }), "You: Nf3 · AI thinking… · 1.2 s · trace …ab12");
});

test("stripParts: no trace id (or no move) leaves the field out", () => {
  assert.equal(text({ you: "e4", ai: "e5", grade: "best", ms: 160, trace: "" }), "You: e4 · AI: e5 · BEST · 0.2 s");
  assert.equal(text({ you: "e4" }), "You: e4");
  assert.equal(text({}), "");
});

test("stripParts: the AI opened (the person plays Black)", () => {
  assert.equal(text({ ai: "e4", grade: "best", ms: 900, trace: "00ff" }), "AI: e4 · BEST · 0.9 s · trace …00ff");
});

test("compactMode: ?compact wins, otherwise about half a screen (800-1100 px)", () => {
  assert.equal(OG.compactMode("1", 400), true);
  assert.equal(OG.compactMode("1", 1920), true);
  assert.equal(OG.compactMode("0", 960), false);
  for (const w of [800, 960, 1100]) assert.equal(OG.compactMode(null, w), true, String(w));
  for (const w of [390, 699, 799, 1101, 1440, 1920]) assert.equal(OG.compactMode(null, w), false, String(w));
  assert.equal(OG.compactMode("", 960), true);
  assert.equal(OG.compactMode("yes", 1920), false);
});

test("layoutMode: ?embed=board is the board-only embed and never the drawer layout", () => {
  assert.deepEqual(OG.layoutMode(null, "board", 960), { embed: true, compact: false });
  assert.deepEqual(OG.layoutMode("1", "board", 1920), { embed: true, compact: false });
  assert.deepEqual(OG.layoutMode(null, "board", 390), { embed: true, compact: false });
});

test("layoutMode: anything but embed=board leaves the normal page and its compact rules alone", () => {
  for (const e of [null, "", "0", "1", "Board", "board "]) assert.equal(OG.layoutMode(null, e, 960).embed, false, String(e));
  assert.deepEqual(OG.layoutMode(null, null, 960), { embed: false, compact: true });
  assert.deepEqual(OG.layoutMode("0", null, 960), { embed: false, compact: false });
  assert.deepEqual(OG.layoutMode(null, "nope", 1440), { embed: false, compact: false });
});

const pts = (s) => s.points.split(" ").map(p => p.split(",").map(Number));

test("arrowShape: e2e4 points up the e-file from White's side, tip inside e4", () => {
  const a = OG.arrowShape("e2e4", false);
  assert.equal(pts(a).length, 7);
  assert.deepEqual(a.start.map(n => +n.toFixed(2)), [4.5, 6.28]);   // e2 is file 4, row 6 from the top; the shaft starts a little way toward e4
  assert.ok(a.tip[0] === 4.5 && a.tip[1] > 4.5 && a.tip[1] < 5, "tip sits just inside e4, short of its centre");
  for (const [x, y] of pts(a)) { assert.ok(x > 4 && x < 5); assert.ok(y > 4.4 && y < 6.6); }
});

test("arrowShape: a flipped board mirrors it through the centre", () => {
  const a = OG.arrowShape("g8f6", false), b = OG.arrowShape("g8f6", true);
  assert.deepEqual(pts(b).map(([x, y]) => [+(8 - x).toFixed(3), +(8 - y).toFixed(3)]), pts(a).map(([x, y]) => [+x.toFixed(3), +y.toFixed(3)]));
});

test("arrowShape: sideways and diagonal moves, promotions and castling keep their squares", () => {
  const rook = OG.arrowShape("a1h1", false);
  assert.ok(rook.tip[0] > 7 && rook.tip[0] < 7.5 && Math.abs(rook.tip[1] - 7.5) < 1e-9);
  const promo = OG.arrowShape("a7a8q", false);
  assert.ok(promo.tip[1] > 0.5 && promo.tip[1] < 1.1 && Math.abs(promo.tip[0] - 0.5) < 1e-9);
  const castle = OG.arrowShape("e8g8", false);
  assert.ok(castle.tip[0] > 6 && castle.tip[0] < 6.5);
  const diag = OG.arrowShape("c1h6", false);
  assert.ok(diag.tip[0] > 7 && diag.tip[1] > 2.5 && diag.tip[1] < 3);
});

test("arrowShape: no arrow without a move", () => {
  for (const v of [null, undefined, "", "e2", "zz99zz", "e2e2"]) assert.equal(OG.arrowShape(v, false), null, String(v));
});

test("nearRect: the strip fades when the pointer is on or just beside it", () => {
  const r = { left: 100, right: 300, top: 500, bottom: 540 };
  assert.equal(OG.nearRect(200, 520, r, 10), true);
  assert.equal(OG.nearRect(95, 520, r, 10), true);
  assert.equal(OG.nearRect(80, 520, r, 10), false);
  assert.equal(OG.nearRect(200, 480, r, 10), false);
  assert.equal(OG.nearRect(200, 520, null, 10), false);
});
