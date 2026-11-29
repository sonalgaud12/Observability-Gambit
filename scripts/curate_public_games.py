#!/usr/bin/env python3
"""Build the public replay folder (deploy/public-data) from the AI runs in the
private nicolevanderhoeven/gambit-data repo.

usage: curate_public_games.py SRC OUT
  SRC  a folder holding one folder per release, each with data/games.jsonl and
       data/moves.jsonl (what `gh release download <tag>` plus tar xzf gives):
         SRC/real-3-claude-opus-5-5-medium/data/games.jsonl ...
  OUT  where to write games.jsonl and moves.jsonl (deploy/public-data)

It copies only the games in PICKS, only the fields that gambit's own records
define (so a field added to a source file later is dropped, not published),
prefixes each game id with the run so ids are unique, and blanks the trace id
(there is no public trace to open). It never reads traces, prompts or the live
data folder. It refuses a game that has a mode or a player label (a game a
person played) and stops if a pick's facts do not match its note.

model.json is built separately, from all picked runs' full data:
  gambit analyze -data POOLED -out OUT_DIR   (see deploy/public-data/README.md)
"""
import json, sys, os, collections

RUNS = {  # slug -> release tag
    "opus": "real-3-claude-opus-5-5-medium",
    "sonnet": "real-3-claude-sonnet-5-5-medium",
    "haiku-high": "real-3-claude-haiku-5-5-high",
    "haiku-low": "real-3-claude-haiku-5-5-low",
    "luna-high": "real-3-gpt-6-luna-high",
    "luna-medium": "real-3-gpt-6-luna-medium",
    "luna-low": "real-3-gpt-6-luna-low",
}

# (run slug, game id, expected outcome for the agent, expected plies, note)
PICKS = [
    ("opus", "g20261124T012151-0037", "win", 56, "Opus 5.5: a clean win, no blunders in 56 plies"),
    ("opus", "g20261124T111707-0007", "loss", 57, "Opus 5.5: its worst loss, ten blunders and mated in 57 plies"),
    ("opus", "g20261124T121455-0038", "loss", 94, "Opus 5.5 is ahead on move 42, then puts its queen where it is taken for free, calling it a queen trade"),
    ("opus", "g20261124T115501-0029", "loss", 55, "Opus 5.5 spots the refutation (Qxh7+) on move 26, decides it does not work, and is mated"),
    ("opus", "g20261124T112228-0010", "draw", 117, "Opus 5.5 has a forced mate on the board, then stalemates Stockfish: a win thrown away"),
    ("sonnet", "g20261124T034338-0001", "win", 74, "Sonnet 5.5: a clean win, no blunders in 74 plies"),
    ("sonnet", "g20261124T044655-0044", "loss", 172, "Sonnet 5.5: its worst loss, nine blunders over 172 plies"),
    ("sonnet", "g20261124T054246-0087", "draw", 112, "Sonnet 5.5 is winning, then the game ends in stalemate"),
    ("haiku-high", "g20261124T045520-0103", "loss", 49, "Haiku 5.5 high thinks for 79 seconds about move 24, four times its usual, then allows mate in one"),
    ("haiku-high", "g20261124T061143-0127", "win", 28, "Haiku 5.5 high: its fastest clean win, mate in 28 plies with no blunders"),
    ("haiku-high", "g20261123T232853-0002", "loss", 50, "Haiku 5.5 high: five blunders and mated in 50 plies"),
    ("haiku-low", "g20261124T002429-0022", "loss", 46, "Haiku 5.5 low plays a knight check on move 21 that Stockfish simply takes"),
    ("haiku-low", "g20261123T232853-0000", "loss", 84, "Haiku 5.5 low: its worst game, nine blunders over 84 plies"),
    ("luna-high", "g20261124T180152-0072", "win", 83, "GPT-6 Luna high: its one win in 100 games"),
    ("luna-high", "g20261124T181323-0073", "draw", 78, "GPT-6 Luna high is winning, then the game ends in stalemate"),
    ("luna-medium", "g20261124T152745-0072", "win", 63, "GPT-6 Luna medium: one of its 3 wins in 100 games"),
    ("luna-medium", "g20261124T154940-0082", "loss", 158, "GPT-6 Luna medium: a long loss, seven blunders over 158 plies"),
    ("luna-low", "g20261124T113728-0089", "win", 174, "GPT-6 Luna low: its one win in 100 games, a 174-ply grind"),
]

GAME_FIELDS = ["game_id", "provider", "model", "agent_color", "opponent_elo", "result", "method", "plies", "pgn",
               "started_at", "blunders", "mistakes"]
MOVE_FIELDS = ["game_id", "ply", "move_number", "color", "provider", "model", "trace_id", "fen_before", "san", "uci",
               "legal_move_count", "in_check", "material_balance", "latency_ms", "chat_calls", "input_tokens",
               "output_tokens", "reasoning_tokens", "tool_calls", "illegal_attempts", "finish_length", "fallback",
               "timed_out", "llm_errors", "reasoning", "eval_before_cp", "eval_after_cp", "cp_loss",
               "win_chance_drop", "class", "best_move"]


def outcome(g):
    r, c = g["result"], g["agent_color"]
    if (r == "1-0" and c == "white") or (r == "0-1" and c == "black"): return "win"
    if (r == "1-0" and c == "black") or (r == "0-1" and c == "white"): return "loss"
    return "draw"


def jsonl(path):
    with open(path) as f:
        for line in f:
            if line.strip(): yield json.loads(line)


def main(src, out):
    games, moves, log = [], [], []
    for slug, gid, want, plies, note in PICKS:
        tag = RUNS[slug]
        d = os.path.join(src, tag, "data")
        g = next((g for g in jsonl(os.path.join(d, "games.jsonl")) if g["game_id"] == gid), None)
        if g is None: sys.exit(f"{tag}: no game {gid}")
        if g.get("mode") or g.get("player"): sys.exit(f"{gid}: a person's game (mode/player set); never public")
        if outcome(g) != want or g["plies"] != plies:
            sys.exit(f"{gid}: note says {want} in {plies} plies, data says {outcome(g)} in {g['plies']}")
        new = f"{slug}-{gid}"
        rec = {k: g[k] for k in GAME_FIELDS if k in g}
        rec.update(game_id=new, note=note, batch=tag)
        mv = [m for m in jsonl(os.path.join(d, "moves.jsonl")) if m["game_id"] == gid]
        if not mv: sys.exit(f"{gid}: no moves")
        for m in mv:
            if m.get("mode"): sys.exit(f"{gid}: a move with mode {m['mode']!r}")
            r = {k: m[k] for k in MOVE_FIELDS if k in m}
            r.update(game_id=new, trace_id="")
            moves.append(r)
        games.append(rec)
        log.append((new, outcome(g), g["plies"], g["blunders"], len(mv)))
    os.makedirs(out, exist_ok=True)
    with open(os.path.join(out, "games.jsonl"), "w") as f:
        for g in games: f.write(json.dumps(g, ensure_ascii=False) + "\n")
    with open(os.path.join(out, "moves.jsonl"), "w") as f:
        for m in moves: f.write(json.dumps(m, ensure_ascii=False) + "\n")
    for row in log: print(*row)
    print(f"{len(games)} games, {len(moves)} moves -> {out}")


def pooled(src, out):
    """All picked runs' full data, ids prefixed the same way, for `gambit analyze`."""
    os.makedirs(out, exist_ok=True)
    with open(os.path.join(out, "games.jsonl"), "w") as fg, open(os.path.join(out, "moves.jsonl"), "w") as fm:
        for slug, tag in RUNS.items():
            d = os.path.join(src, tag, "data")
            for g in jsonl(os.path.join(d, "games.jsonl")):
                g["game_id"] = f"{slug}-{g['game_id']}"; fg.write(json.dumps(g) + "\n")
            for m in jsonl(os.path.join(d, "moves.jsonl")):
                m["game_id"] = f"{slug}-{m['game_id']}"; fm.write(json.dumps(m) + "\n")


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "--pooled":
        pooled(sys.argv[2], sys.argv[3])
    elif len(sys.argv) == 3:
        main(*sys.argv[1:])
    else:
        sys.exit(__doc__)
