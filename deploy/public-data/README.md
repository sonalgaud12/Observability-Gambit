# Public replay data

The recorded games anyone may watch on the site, and the risk model that draws their timeline.
`gambit serve --public-data deploy/public-data` loads them; an anonymous visitor sees these and nothing
else. They are mounted read-only into the game container (`deploy/gcp/docker-compose.prod.yaml`).

| File | What it is |
|---|---|
| `games.jsonl` | 18 games: the fields `gambit` itself defines, plus `note` (why the game was picked), `title` and `model_label` (the short name and model shown in the game picker) and `batch` (the release it came from) |
| `moves.jsonl` | the agent's 775 moves in those games: grade, latency, tokens, retries and the model's visible answer text |
| `model.json` | the risk model for the timeline: weights only, trained on all 800 games of the seven real-3 runs |

## What is not here

Traces, prompts, system prompts, thinking text, the live `./data` folder, and any game a person played.
`trace_id` is blanked (there is no public trace to open), so no "Open trace" links appear. The loader
refuses a game with a `mode` or a `player` label.

## How it was made

From the AI runs in the private repo `nicolevanderhoeven/gambit-data` (releases `real-3-*`: Opus 5.5 medium,
Sonnet 5.5 medium, Haiku 5.5 high and low, GPT-6 Luna high, medium and low; the models played Stockfish at Elo 1400):

```bash
for t in real-3-claude-opus-5-5-medium real-3-claude-sonnet-5-5-medium real-3-claude-haiku-5-5-high \
         real-3-claude-haiku-5-5-low real-3-gpt-6-luna-high real-3-gpt-6-luna-medium real-3-gpt-6-luna-low; do
  mkdir -p src/$t && gh release download $t -R nicolevanderhoeven/gambit-data -p "$t.tar.gz" -D src/$t
  (cd src/$t && tar xzf $t.tar.gz data/games.jsonl data/moves.jsonl)   # not the traces
done
python3 -I scripts/curate_public_games.py src deploy/public-data
python3 -I scripts/curate_public_games.py --pooled src pooled && gambit analyze -data pooled -out out-public
cp out-public/model.json deploy/public-data/model.json
gitleaks dir deploy/public-data
```

`scripts/curate_public_games.py` holds the list of picks and the reason for each; it stops if a pick's
facts (result, length) do not match its note. Game ids are prefixed with the run (`opus-g2026...`) because
two runs reused the same ids.

## The picks

Each game's reason is its `note` in `games.jsonl`, shown on the replay page. They were chosen to be interesting,
not typical: for each model a clean win and its worst loss, the blunders the talk uses (Haiku 5.5 high, move 24;
Opus 5.5, moves 26 and 42), wins thrown away by stalemate, and each Luna effort's wins.

## Before changing it

Run a secret and personal-data scan on the result (`gitleaks dir deploy/public-data`, plus a search for
e-mail addresses, home-directory paths and URLs), and check that no game has `mode` or `player` set.
Check the Anthropic and OpenAI terms on publishing model output.
