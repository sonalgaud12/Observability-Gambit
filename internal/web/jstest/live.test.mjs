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
