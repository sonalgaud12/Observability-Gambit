# The Observability Gambit

**Can OpenTelemetry traces predict when an LLM blunders?**

**Slides:** [gra.fan/gambitslides](https://gra.fan/gambitslides), presented at
Open Source Summit Japan 2026 (OSS Japan 2026).

**Recording:** [The Observability Gambit: Can Traces Predict When an LLM Blunders?](https://www.youtube.com/watch?v=jLAEidpfwxE),
Open Source Summit Japan 2026.

An LLM agent plays chess against Stockfish. Every move is a trace, instrumented
with the `gen_ai.*` semantic conventions. A second Stockfish grades every move
at fixed depth, which gives observability something it rarely has: an
objective scoreboard. A vendor-neutral Collector pipeline joins the two, and
the analysis asks whether the traces saw the blunder coming.

Everything is Go, and everything runs locally.

```
                 ┌─────────────── gambit play ───────────────┐
 OpenAI-compat.  │  agent ──chat/tools/retries──▶ LLM         │
 LLM endpoint ◀──┤  Stockfish (opponent)  Stockfish (grader)  │
                 └──────────────┬────────────────────────────┘
                                │ OTLP (one trace per agent move)
                       ┌────────▼─────────┐
                       │  OTel Collector  │
                       └─┬──────┬──────┬──┘
     traces/all ─────────┘      │
     ClickHouse + OTLP-JSON + Tempo (every trace)
     (SQL correlation, replay)  │
                     spanmetrics ─▶ Prometheus (exemplars ─▶ Tempo)
                                │
                             Grafana
```

## Trace shape

One trace per agent move, tied together per game by `gen_ai.conversation.id`:

```
chess.move                         root: chess.* context + the label
├── invoke_agent chess-agent       the decision; its duration is the latency feature
│   ├── chat gpt-4o-mini           gen_ai.* request/response/usage, finish reason
│   ├── chess.validate_move        candidate "Qh5" → illegal (error.type=illegal_move)
│   ├── chat gpt-4o-mini           the retry
│   ├── execute_tool threats       "knight on c6 can take your queen on d4"
│   ├── chat gpt-4o-mini
│   └── chess.validate_move        candidate "Qd1" → legal
└── chess.evaluate                 Stockfish depth 14: cp loss, win-chance drop, class
```

Grading is a **sibling** of the decision, not a child, so decision latency never
includes engine time. The label lives on the root span, so a trace can be
found by its grade (`chess.move.class`) in Tempo or ClickHouse.

Alongside the traces, the SDK sends the GenAI convention **metrics**
(`gen_ai.client.inference.*`, `gen_ai.invoke_agent.*`,
`gen_ai.execute_tool.duration`) and **events** as log records: Stockfish's grade
becomes a `gen_ai.evaluation.result` event correlated with the
`invoke_agent` span. [docs/semconv-coverage.md](docs/semconv-coverage.md)
lists every key, metric and event, and what the conventions do not cover.

## Quick start (no API key)

Needs Go 1.23+, Docker, and Stockfish (`brew install stockfish` / `apt install stockfish`).

```bash
make up          # Collector, Tempo, ClickHouse, Prometheus, Grafana
make rehearse    # 50 games with the offline mock model
make analyze     # out/report.md + out/model.json
make serve       # stage UI on http://localhost:8080
```

Then open Grafana (http://localhost:3000; traces are in Explore, on the Tempo datasource) and the UI.

> **About the mock model.** It has a hidden "stress" variable that rises during
> the game and drives *both* its telemetry and its blunders, so every
> correlation in mock data was put there on purpose. It exists to rehearse the
> pipeline and the stage flow. Mock spans carry `gambit.llm.mock=true`, the
> report and UI are stamped "mock", and none of it is a finding.

## Real runs

Any OpenAI-compatible endpoint works, and Claude has its own client (below).

```bash
# OpenAI
export OPENAI_API_KEY=sk-...
make play GAMES=200 MODEL=gpt-4o-mini

# Ollama, fully local
make play GAMES=200 MODEL=llama3.1:8b BASE_URL=http://localhost:11434/v1 PROVIDER=ollama

# Any other compatible gateway
./bin/gambit play --base-url https://<gateway>/v1 --provider <name> --model <model> --games 100

# Claude, over Anthropic's native Messages API (see below)
export ANTHROPIC_API_KEY=sk-ant-...
./bin/gambit play --provider anthropic --model claude-haiku-5-5 --max-tokens 4096 --games 100
```

### Claude and its reasoning

`--provider anthropic` calls Anthropic's native Messages API (`POST /v1/messages`)
instead of the OpenAI-compatible Chat Completions client, which stays the
default for every other provider. The compatibility endpoint returns no thinking
text and no thinking-token count, so with it the reasoning attributes stay empty
for Claude. The native client asks for adaptive thinking with summaries
(`thinking: {type: "adaptive", display: "summarized"}`; Claude 5 models reject
`budget_tokens` and disabled thinking) and maps what comes back:

- the thinking summary becomes the `reasoning` part of `gen_ai.output.messages`
  (opt-in content, like every message);
- `usage.output_tokens_details.thinking_tokens` becomes
  `gen_ai.usage.reasoning.output_tokens`. The API reports it as part of
  `output_tokens`, as the convention wants. It is the raw reasoning the model
  generated, not the length of the summary. If a response lacks that field
  (an older model or a proxy), the attribute is left off rather than estimated;
- Anthropic's `input_tokens` excludes cached tokens, so the span's
  `gen_ai.usage.input_tokens` is input + cache read + cache write, with
  `gen_ai.usage.cache_read.input_tokens` and `.cache_write.input_tokens` as
  subsets of it;
- `gen_ai.response.finish_reasons` carries Anthropic's own value: `end_turn`,
  `tool_use`, `max_tokens`, `stop_sequence` or `refusal`. A refusal is a normal
  200 response with no content, so the agent sees an unreadable answer and
  retries; `max_tokens` sets `finish_length` like OpenAI's `length` does.

The thinking blocks (with their signatures) are sent back unchanged on the next
request, across tool rounds and illegal-move retries.

| Flag | Default | What it does |
|---|---|---|
| `--provider anthropic` | `openai` | Use the native Anthropic client. Key from `ANTHROPIC_API_KEY` (or `GAMBIT_API_KEY`); an OpenAI key is never sent. The base URL defaults to `https://api.anthropic.com` (a trailing `/v1` is fine). |
| `--effort` | the model's default | `low`, `medium`, `high`, `xhigh`, `max`: sent as `output_config.effort` and recorded as `gen_ai.request.reasoning.level`. Claude Haiku 5.5 defaults to `medium`. Also `GAMBIT_EFFORT`. With `serve --models`, it tunes the Claude option only. |
| `--llm-timeout` | 10m for `anthropic`, 3m otherwise | HTTP timeout for one model call, thinking included. |
| `--temperature` | provider default for `anthropic` | Claude 5 models reject any value but their default, so the 0.7 used elsewhere is not sent unless you pass `--temperature`. |

Thinking counts against `--max-tokens`: a cap sized for a short answer can be
used up by thinking (`finish_reasons=max_tokens`, no text). Use 4096 or more,
or a lower `--effort`.

**Thinking and the stage clock.** Thinking counts against the same per-move cap as
the answer, so `serve --live` sets `--move-timeout auto` by effort
(see the `--move-timeout` row under human mode) instead of a flat 15s. The numbers are estimates, not measurements: play a game at
the effort you will use on stage and adjust. The trade-off:

- *Shorter cap, lower effort:* a snappier clock, but the cap can cut off a model
  that is still thinking, and the move becomes a random fallback flagged
  `timed_out`. That can be a good demo of a blunder, and a bad one of the model.
- *Longer cap, higher effort:* better moves and richer reasoning in the trace, but
  the human waits longer each move, and a model that hangs takes the whole cap to
  be noticed. The live clock (amber, then red) is drawn against the cap, so a 60s
  cap looks like a slow model, not a stuck one.
- Collector sampling is no longer a limit: every trace goes to Tempo (see "Trace
  links and the Collector"), and the "Open trace" link is offered after the move is
  graded, so a long move's trace is complete by then.
- The coach (one comment per human move) has its own fixed 25s cap per call. On
  Claude it ignores `--effort`: it always asks for `low` effort with a 2048-token
  cap so thinking cannot crowd out its few sentences.

Nothing here calls the API in tests; they use canned Messages API responses.
CI runs `go vet`, `go build` and `go test` on every pull request.

### OpenAI reasoning models: see the reasoning in the trace

OpenAI's Chat Completions API reports how many reasoning tokens a model spent
(`gen_ai.usage.reasoning.output_tokens`) but never the reasoning itself. Its
Responses API returns a *summary* of the reasoning, so `--provider
openai-responses` calls that API instead, and the summary lands in the trace as
a `reasoning` part of `gen_ai.output.messages` (with content capture on, see
[Telemetry configuration](#telemetry-configuration)). The spans are the same
as for any OpenAI call (`gen_ai.provider.name=openai`); only the API differs.

```bash
export OPENAI_API_KEY=sk-...
GAMBIT_EFFORT=low make play GAMES=200 MODEL=gpt-5.4-mini PROVIDER=openai-responses
make live MODEL=gpt-5.4-mini PROVIDER=openai-responses LIVE_ARGS='--effort low'
```

`--effort` (`none`, `minimal`, `low`, `medium`, `high` or `xhigh`, depending on
the model; sent as `reasoning.effort`) and `--llm-timeout` (10m for this
provider) are the flags described under Claude above.

| Flag | Default | What it does |
|---|---|---|
| `--provider openai-responses` | `openai` | Use the Responses API (`POST {base-url}/responses`). Same `--base-url`, `--model` and key (`OPENAI_API_KEY` / `GAMBIT_API_KEY`) as before. Reasoning models only: `gpt-4o-mini` and other non-reasoning models reject the reasoning settings, so keep those on `--provider openai`. |
| `--temperature`, `--max-tokens` | provider default, 4096 | With `openai-responses` the defaults change: reasoning models reject a non-default temperature, and the output cap counts the reasoning tokens, so 1024 would cut moves off. Set either one to override. |

Things to know:

- **A summary, not the raw reasoning.** `reasoning.summary` is `auto`, which
  OpenAI resolves to `detailed` for the 5.4 models. The raw chain of thought is
  never returned. Summaries worked on `gpt-5.4-mini` and `gpt-5.4-nano` without
  organisation verification (checked 2026-11-22); other models may need it, see
  [OpenAI's reasoning guide](https://platform.openai.com/docs/guides/reasoning).
- **Nothing is stored.** Every request sends `store: false` and the whole
  conversation. The model's reasoning items come back encrypted
  (`reasoning.encrypted_content`) and the client sends them back on the next
  turn of the same move (a tool call, an illegal-move retry), which is what the
  API needs to keep reasoning across a function call. Chaining with
  `previous_response_id` would need `store: true` and does not suit the agent,
  which rebuilds its message list on every retry.
- **The stage clock.** Reasoning counts against the per-move cap, so
  `serve --live` with `--move-timeout auto` treats this provider like Claude:
  the cap grows with `--effort` (see the `--move-timeout` row under human
  mode; the numbers are estimates, tune them for the model you use).
- **Seed and stop sequences are not sent.** The Responses API has neither.
- **Finish reasons match Chat Completions** (`stop`, `tool_calls`, `length`,
  `content_filter`): `length` is a response that ran out of `max_output_tokens`.

Useful knobs (`./bin/gambit play -h` for all):

| Flag | Default | Why it matters |
|---|---|---|
| `--opponent-elo` | 1400 | Pick it so the model loses slowly. Too strong and every game is decided by move 15. |
| `--tools` | true | `legal_moves` and `threats` tools add `execute_tool` spans, a possible signal. |
| `--legal-moves-in-prompt` | false | Fewer illegal moves, but retries are one of the signals you're testing. |
| `--grader-depth` | 14 | Higher is a better label, slower runs. 14 is plenty for club-level blunders. |
| `--temperature` | 0.7 | Some variance makes per-move differences visible. |

**Budget before you run.** A game is about 40 agent moves, each 1–4 chat calls
of roughly 500–1,500 input tokens. Run 5 games first and read the token totals
in `data/moves.jsonl` before launching hundreds.

## Send to Grafana Cloud (optional)

By default nothing leaves your machine. To also send the traces to a Grafana
Cloud stack, copy `.env.cloud.example` to `.env.cloud` (git-ignored), fill in
the OTLP endpoint, instance ID and token, then use `make up-cloud` instead of
`make up`. The local pipelines (ClickHouse, Tempo, file, spanmetrics) are
unchanged; `collector/cloud.yaml` adds a trace, a metrics and a logs pipeline
beside them.

It does three things on the Cloud copy only:

- Copies `gen_ai.input.messages` / `gen_ai.output.messages` /
  `gen_ai.system_instructions` to `gambit.prompt.input` / `gambit.prompt.output`
  / `gambit.prompt.system`. Grafana Cloud intentionally strips the original
  attributes from stored spans (open-source Tempo keeps them), so this keeps the
  prompts queryable. With content going to events (`EVENT_ONLY` or
  `SPAN_AND_EVENT`), the same content is also sent as the
  `gen_ai.client.inference.operation.details` log event, which is expected to
  show up in Loki. That path has not been tested against a real Grafana Cloud
  stack yet, so treat it as expected behaviour rather than something verified.
- Sets `agento11y.record=true`, so conversations also show up in Grafana Cloud
  Agent Observability.
- Adds `gambit.run` and `gambit.model` resource attributes (from `GAMBIT_RUN`
  and `GAMBIT_MODEL`, defaulting to `local` and `unknown`) so dashboards can tell
  runs apart.
- The game itself adds a `gambit.effort` resource attribute with the reasoning effort
  the model actually runs at (`--effort` or `GAMBIT_EFFORT`, but GPT-6 Luna keeps
  its own `low`), so traces and metrics can be grouped by effort. It is left off
  for the mock model and when `--models` mixes presets with different efforts.

If any of the three required settings is missing, `make up-cloud` stops with an
error rather than starting a Collector that quietly drops spans. If the
endpoint or token is wrong, the Collector logs `Exporting failed` for
`otlphttp/grafana` (`make logs`), while the local stores keep working.

## Analysis

```bash
./bin/gambit analyze --label blunder        # or --label mistake+ if blunders are rare
```

It compares four models on held-out games:

| Model | Features | Question it answers |
|---|---|---|
| `position` | move number, legal moves, check, material | Baseline: no telemetry at all |
| `trace` | this move's latency, tokens, tool calls, retries, finish reason | Is there signal in a single trace? |
| `at_move` | position + this move's trace | Could we veto the move **before it hits the board**? |
| `forecast` | position + the previous 3 moves' traces | Could we warn **before the move is even requested**? |

`forecast` is the "before move 23" question. Telemetry earns its keep only where
it beats `position` by more than the bootstrap confidence interval.

### Methodology traps, already handled

- **Decided positions can't blunder.** Once a side is lost, winning chances are
  pinned near zero and no move registers as a blunder. Unfiltered, "the losing
  side never blunders" looks like a great predictor. The mock data showed it
  plainly: material balance hit AUC 0.90. `--max-abs-eval 400` (the default)
  analyses only contested positions. It's a row filter on the label's own
  scale, never a feature.
- **Split by game, not by move.** Moves in one game aren't independent; a
  random move split leaks. The bootstrap also resamples whole games.
- **No label leakage.** Feature extractors never read `chess.eval.*` or
  `chess.move.class`, and history features only see earlier moves (unit-tested).
- **Win chances, not raw centipawns.** Classes use Lichess-style thresholds on
  the drop in winning chances (0.1 / 0.2 / 0.3).

The same join works in SQL against ClickHouse: `make sql` runs
`sql/correlation.sql`, which builds a per-move feature/label view from raw spans
with nothing but `TraceId` joins. That's the reusable takeaway: attach a
ground-truth label to the trace, then join it back to the trace's own telemetry.

## Data

- **[Observability Gambit on Hugging Face](https://huggingface.co/datasets/nicolevdh/observability-gambit)**
  is the curated dataset (moves, games and positions), released under CC BY 4.0.
  Download and cite it from there.
- **[gambit-data](https://github.com/nicolevanderhoeven/gambit-data)** holds the
  raw run recordings and the scripts that build the dataset from them.

## Stage runbook

**Before the talk**
1. Collect real games a week ahead, then `make analyze`.
2. In the UI, games are sorted by their worst blunder. Pick the one with the best
   story (ideally a hanging queen with risk climbing in the moves before it).
3. `make replay GAME=<id>` so that game's traces are fresh in Tempo, and check
   that the UI's "Open trace" links resolve.
4. Record a screen capture of the whole flow as a fallback.

**On stage** (no live LLM calls, no Wi-Fi dependency)
1. `make serve`, open `http://localhost:8080/replay.html?game=<id>`, press <kbd>space</kbd>.
   Playback pauses automatically on the blunder.
2. The moves before it: the **Incoming** panel shows the forecast risk for the
   agent's next move, computed from previous traces only.
3. The blunder lands. The engine's preferred move is outlined in green.
4. **Open trace**: the retries, the tool calls, the model's own reasoning (content
   capture is on).
5. Grafana: blunder rate by latency decile from ClickHouse, then click an
   exemplar dot on the latency panel to land on a real trace.
6. Close with the report's model table: where telemetry beat the baseline, and where it didn't.

Keyboard: <kbd>←</kbd>/<kbd>→</kbd> step, <kbd>space</kbd> play, <kbd>b</kbd> next blunder.
Every state is a URL (`?game=…&ply=…`), so you can bookmark exact moments.

## Public tier and login (shared deployment)

The deployed site has a public part anyone can open, a human-mode part (it spends model tokens) that is
open to anyone only with `--public-play`, and a passcode-only part:

| Public (no login, no model call) | Human mode: public with `--public-play`, else passcode only | Passcode only |
|---|---|---|
| `/` landing, `/tutorial.html` (EN/JA), `/replay.html` (a curated set of recorded games), `/results.html`, `/login.html`, static files, `GET /api/config`, `/api/games`, `/api/game` | `/live.html`, `/api/live/*` (play, the coach) | `/login`, the dashboards (`dash.<domain>`), the full game list, and every path not listed |

Two layers enforce it, both default-deny. Caddy (`deploy/gcp/Caddyfile`) asks for the passcode on every
path that is not on its allowlist, and sets `X-Gambit-User` to the passcode's name. The game server,
started with `--require-login` (`internal/web/auth.go`), refuses the same paths without that header, so
a request that somehow skipped the proxy still gets 401, and a route added later is private until it is
added to `publicPaths`. Passcodes cannot be requested: the owner adds them with
`deploy/gcp/rotate-passcode.sh`, and the login page says so.

With `--public-play` (the deployment's default, `GAMBIT_PUBLIC_PLAY`) anyone may play the agent without a
passcode. Caddy lets the human-mode paths through without one, and the game server labels such a game
`gambit.player.label = "public"`; a request that carries a passcode is still checked and keeps its own label
(the name `public` is reserved, so it always means "anyone"). Only the player who started a game may move,
resign or ask the coach in it (HTTP 403 for anyone else); anyone with its ID may watch. A public player still
sees only the curated recorded games and gets no trace links (Grafana stays behind the passcode). Pair it with
the game limits below: they are what bounds the spend.

`--public-data DIR` is a read-only folder of curated games (`deploy/public-data`: `games.jsonl`,
`moves.jsonl`, `model.json`). An anonymous visitor sees only those games. Games in `--data`, which include
every game a person played with their passcode label, are shown only to someone who is logged in.
Without `--require-login` (a laptop) nothing changes: no login, everything open.

## Human mode: play the agent

`gambit serve --live` adds a second page, `/live.html`, where a person plays the
agent instead of Stockfish (or, as an extra choice, plays Stockfish itself: see
"Playing Stockfish instead of the AI" below). The audience watches the agent think (a clock, chat
calls, tokens and retries ticking up), sees its move land, then watches
Stockfish grade it and opens that move's trace. The recorded-game replay is
untouched, now at `/replay.html` (`/` is a landing page with cards for the tutorial, the
recorded games, the results and, when human mode is on, Play the agent), and `/live.html` links back to it.

The **Tutorial** tab (`/tutorial.html`) is one guided path for someone new to
chess *and* to all this, in English or Japanese (the English / 日本語 toggle; the
choice is remembered in the browser, and `?lang=ja` sets it). Part 1, *How to
play chess*, teaches the board, every piece, check, checkmate, draws, castling,
en passant, promotion and a few beginner ideas, with a small position per lesson
you can click. Part 2, *How to read the coaching*, walks through a move, its
trace, blunder grading and predicting a blunder from telemetry. Links look like
`/tutorial.html?part=2&step=3&lang=ja`. It runs on bundled data, so it needs no
API key and no Stockfish, and works without `--live`; the link to the live page
only appears when human mode is on. The Japanese text is machine-assisted and
needs a native speaker's review. The squares each lesson highlights come from the
Go move generator: `go test ./internal/web -run TestTutorialLessonData
-update-lessons` rewrites them in `tutorial.html`, and plain `go test` fails if
they drift.

```bash
make live-mock                     # offline mock model, no API key (rehearsal)
make live MODEL=gpt-4o-mini        # a real model, same variables as `make play`
make live MODEL=llama3.1:8b BASE_URL=http://localhost:11434/v1 PROVIDER=ollama
# then open http://localhost:8080/live.html
```

It needs Stockfish (it grades every move, the person's and the agent's) and the usual Collector stack if
you want the traces (`make up`). Without a Collector the game still plays and is
still recorded to `data/`. Flags (`./bin/gambit serve -h`; pass extras with
`LIVE_ARGS='...'`): the model flags are the ones `play` takes, except that the
model is `--agent-model` here because `--model` is the analysis bundle.

| Flag | Default | What it does |
|---|---|---|
| `--live` | off | Turn human mode on. Without it, `serve` is the replay UI only. |
| `--move-timeout` | `auto` (15s) | Hard cap on one agent move, retries and tool calls included. A duration, `0` for no cap, or `auto`: 15s, or longer when Claude thinks (20s at `--effort low`, 30s at `medium` or the model's default, 60s `high`, 90s `xhigh`, 120s `max`). Also `GAMBIT_MOVE_TIMEOUT`. See "Claude and its reasoning". |
| `--script` | none | Scripted opening: the human's moves, e.g. `"e4 Nf3 Bc4"`. Editable in the UI. |
| `--trace-delay` | 5s | How long after a move is graded its "Open trace" link is offered (see below). |
| `--grader-depth` | 14 | Same label as batch games. |

For a shared deployment (see [`deploy/gcp/README.md`](deploy/gcp/README.md)) there are more
flags. All are off by default, so on a laptop nothing changes:

| Flag | What it does |
|---|---|
| `--models haiku-5.5,luna-6` | Offer exactly these models; the player picks one per game on the start screen. The first is the default (`--default-model`). Each needs its key (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`) and replaces `--agent-model`, `--base-url`, `--provider`. `haiku-5.5` uses the native Anthropic client and `luna-6` the native OpenAI Responses client (effort `low`), so both show reasoning. |
| `--exclusive` | A new game while one is running gets HTTP 409 instead of abandoning it. |
| `--max-games-per-hour`, `--max-games-per-day` | Cap game starts; beyond it HTTP 429 with a `Retry-After` header. |
| `--max-spend-per-day` | Refuse new AI games (HTTP 429, `Retry-After` until 00:00 UTC) once today's estimated model spend, in US dollars, reaches this. Each agent move and coach call is priced from its token counts at the model's list price (`cmd/gambit/models.go`). A game already running goes on (its token budget still bounds it), and Stockfish games stay open. An estimate and a safety net under the provider-side limits, not the bill. |
| `--limits-file` | Keep the game-start counts and today's spend in this JSON file, so restarting the server does not reset the caps. |
| `--public-play` | With `--require-login`: anyone may play the agent without a passcode, labelled `public` (see "Public tier and login"). |
| `--idle-timeout` | End a game whose human has not moved for this long. |
| `--game-token-budget` | End a game once the agent used this many input+output tokens. The coach has its own allowance of half that, counted apart, so it never ends a game. |
| `--no-coach` | Turn the coach off. |
| `--stockfish-opponent` | On by default: also offer Stockfish as an opponent on the start screen (`--stockfish-opponent=false` hides it). See below. |
| `--stockfish-elo` | Strength of the Stockfish opponent as `UCI_Elo`: default 1400, clamped to 1320-3190. Server config only; a player cannot change it. |
| `--stockfish-movetime` | Stockfish opponent think time per move in ms: default 100, at most 5000. |

`GET /healthz` answers `ok` (for uptime checks). A reverse proxy that authenticates players can pass
the name in an `X-Gambit-User` header; it becomes `gambit.player.label` on that game's traces and
`player` in `games.jsonl`.

### Playing Stockfish instead of the AI

Every AI move is a paid model call. Stockfish is free and already runs on the
game server (as the grader, and as the opponent in the batch runs), so the start
screen also offers it as an opponent, next to the AI models: *Play against
Stockfish (about 1400 Elo)*. The AI opponent stays the default and is what the
talk uses; this is an extra choice, for example for a game that anyone may
play in the Grafana Arcade on Grafana Play.

A game against Stockfish:

- **calls no model.** There is no agent, no coach (so no coach comments or "Ask
  the coach why", which would be model calls), no token and no `gen_ai.*` span,
  attribute or event. `--game-token-budget` therefore never ends it.
- **plays at a beginner's strength.** The server starts one Stockfish per game
  with `UCI_LimitStrength` and `UCI_Elo` from `--stockfish-elo` (1400 by
  default, like the batch opponent) and `--stockfish-movetime`. The request can
  only pick Stockfish (`"model":"stockfish"`); it cannot set the strength. The
  engine process is closed when the game ends. It is a separate process from the
  grader, which stays at depth 14.
- **is graded like any other game.** The human's moves get the same grade and
  "a better move was..." note, the same `chess.human_move` trace and
  `human_graded` event. Stockfish's own moves are graded too (they are usually
  best or good, at this strength sometimes not).
- **is not recorded in the dataset.** Nothing is written to `data/` or offered
  under Recorded games, so `gambit analyze` and the replay list never see it. The
  telemetry is the record.

Telemetry for a Stockfish move is still one `chess.move` trace, with an engine
span where the AI game has `invoke_agent` and `chat`:

```
chess.move                         root: chess.* context + the label
├── chess.engine_move              Stockfish's choice (chess.opponent.elo, chess.engine.movetime_ms)
└── chess.evaluate                 the grade, depth 14
```

and, to tell the games apart:

- `gambit.opponent=stockfish` on the root span, `chess.engine_move`, the
  `chess.human_move` trace and the `chess.move` log record. **AI games do not
  carry this attribute**, and their records are unchanged.
- `gambit.run.mode=human-stockfish` instead of `human`. An AI game stays
  `gambit.run.mode=human`, so a query or slide that filters on
  `gambit.run.mode=human` (the deck's live slides) still sees AI games only.
  To count all human-played games, match both values.
- the `chess.move` log record (see below) is written for each graded Stockfish
  move too, with `gambit.run.mode=human-stockfish` and `gambit.opponent=stockfish`.
  Its `chess.move.latency_ms` is Stockfish's think time.

In the event log the Stockfish move arrives as `agent_thinking`, `agent_moved`
and `agent_graded` (with `opponent: "stockfish"` and zeros for tokens and calls),
so the page shows it in the same panel; `game_started` carries `opponent` (`ai`
or `stockfish`).

What public play would still need (not done here): a concurrency story (the
server runs one game at a time: a new game starts over the running one, or is
refused with `--exclusive`; many players at once would need one grader per game
or a pool), rate limits that suit a free opponent (the
per-hour and per-day caps count every game start; the spend limit does not
cover Stockfish games), and a way for the deck to separate
Stockfish games' traces if it wants to show them.

### On stage

1. Start with `make live` (or `live-mock`). Press **New game**, pick a colour.
2. Play by clicking a piece, then a highlighted square. Illegal moves are never
   sent: the UI only offers legal squares, and the server re-checks every move
   and refuses a bad one with a reason. Pawns that reach the last rank ask for
   the piece.
3. **Scripted opening.** The box under the board holds the human's prepared line
   (`e4 Nf3 Bc4`). The board outlines the next scripted move; **space** (or the
   button) plays it through the normal move path, so it is validated like any
   other move. Play something else, or a scripted move stops being legal, and the
   script switches itself off for the rest of the game. Clear the box to play freely.
4. The agent's turn shows a live clock against the move timeout, plus chat calls,
   tokens, tool calls and illegal tries so far. When it moves, its panel shows the
   same chips as the replay and the model's answer; a second later the Stockfish
   grade (best … blunder) appears, and the **Open trace** link follows.
   **Evaluation bar.** The bar beside the board is Stockfish's verdict after each
   graded move, from White's side: White fills from the bottom (it flips when you play
   Black), the split follows the same win-chance curve the grader uses so a small edge
   moves it a little, and the number reads `+1.2`, `-0.8`, `M3` or `-M2`. It reuses the
   grade the server already computes (`eval_white_cp` and `eval_white_mate` on
   `human_graded` and `agent_graded`), so there is no extra search. It starts at 0.0,
   catches up when a grade arrives, and is thin and unlabelled on narrow screens.
   The replay and tutorial pages could reuse `OG.evalShare` and `OG.evalLabel`.
5. **One move list, one last-move strip.** The panel to the right of the board lists every
   move in pairs (`1. Nf3 d5`); each AI move carries its grade chip, think time and the last
   4 characters of its trace ID, and the coach's comment sits under its pair. The list scrolls
   inside its own box and keeps the newest move in view. Under the board a strip shows the
   same fields the deck's slide 7 does, always visible:
   `You: Nf3 · AI: d5 · GOOD · 3.0 s · trace …9e7f` (the suffix is the trace ID's last four
   hex characters, lower case; it is left out if the game has no trace ID, and while the AI
   thinks the strip shows its clock). The AI's move is also shaded violet on the board (both
   squares) until it moves again. Click any move in the list to bring its panel and trace back.
   **Split screen: the full-board layout.** At about half a screen wide (800-1100 px) the page switches to a layout
   where the board takes the whole window width, held to the window height so it is never cut off, and nothing sits
   beside it. The evaluation bar becomes a thin bar along the top (White on the left, Black on the right, the score at
   the end of the leading side). The last-move strip floats over the bottom of the board, one line and
   semi-transparent; it fades out while the pointer is over it, so the squares under it stay playable. The AI's move
   gets an arrow on top of its two shaded squares, until you answer. The state line ("Your move"), the controls (New
   game, Resign, colour, scripted opening), the move list, the coach and the telemetry panel live in a drawer that
   slides in from the right: the **Moves** button in the top bar or the <kbd>M</kbd> key opens and closes it, and
   <kbd>Esc</kbd> closes it. The promotion picker stays on the board and the coach's "Ask the coach why" button works in
   the drawer. The long text (piece key, grade legend, tutorial blurbs, the model's reasoning) folds away.
   `live.html?compact=1` forces the layout at any width, `?compact=0` turns it off; below 800 px or above 1100 px the
   page keeps its stacked or side-by-side layout. The helpers behind the list, the strip and this layout
   (`OG.pairMoves`, `OG.traceSuffix`, `OG.thinkTime`, `OG.stripParts`, `OG.compactMode`, `OG.arrowShape`, `OG.nearRect`)
   are tested in `internal/web/jstest/live.test.mjs`, which `go test ./internal/web` runs.
   `live.html?embed=board` is a board-only mode for an iframe (a Grafana Video panel next to a trace view): no header,
   tabs, evaluation bar, last-move strip, move list, coach or telemetry panel, only the board, the one-line state and
   the controls (colour, opponent, New game, Resign, and the scripted-move button when the opening is scripted). The
   board is the largest square that fits above the controls at any panel size, with no scrollbars. It combines with
   `?game=<id>` and ignores `?compact`. `OG.layoutMode` picks it.
6. When the game ends the status box links to its replay, with the risk timeline.

### What happens when things go wrong

| Situation | What the audience sees | What is recorded |
|---|---|---|
| The model is slow or stuck | The clock turns amber, then red, against the timeout. At the timeout a **random legal move** is played and the panel says **Timed out**; the game goes on. | The decision span has `error.type=timeout`, `gambit.timed_out=true`, `chess.fallback=true`. A deliberately bad trace to open. |
| The model keeps answering with illegal moves | "illegal tries" climbs; after `--retries` a random legal move is played. | Same as a batch game: `chess.validate_move` spans, `chess.fallback=true`. |
| The human tries an illegal move | A toast; nothing is sent. The server also rejects it (HTTP 422). | Nothing. |
| The browser loses the connection | A banner, and the browser reconnects by itself and replays exactly the events it missed (every event has an id; `Last-Event-ID` resumes). | Nothing lost: the game lives on the server. |
| The server is overdue | If an answer is more than 4s past the timeout, a banner says so instead of freezing. | |
| Stockfish cannot grade a move | A warning; the game goes on. | That move is left out of the dataset (its trace is marked as an error). |

**Fallback: a recorded game.** Human mode is the riskiest part of the talk, so
keep the replay ready. The week before, play a rehearsal through `make live-mock`
or `make live` and pick the game you like: every finished game is written to
`data/` like any other, so `make serve` replays it with the risk timeline, and
`make replay GAME=<id>` puts its traces back into the stack. On stage, if the live
game misbehaves, press **Recorded games ▸** (or open `/replay.html?game=<id>` directly): it
is the same board and panels, driven by the recording instead of the model. Also
keep a screen capture.

### What gets recorded

An agent move in a human game is traced exactly like one in a batch game (same
spans, same attributes, graded by the same second Stockfish), with these extras:

- `gambit.run.mode=human` and `chess.opponent.type=human` on the root span (the
  mode is also on `invoke_agent`, so it is on the span early). Batch games
  carry neither. (A game against Stockfish uses `gambit.run.mode=human-stockfish`
  and `gambit.opponent=stockfish` instead; see above.)
- `data/moves.jsonl` and `data/games.jsonl` rows with `"mode":"human"`, and
  `"timed_out":true` on a move cut off by the timeout. The game id starts with `h`.
- `gambit analyze --mode engine|human|all` picks which games the analysis uses.
  The default, `engine`, leaves human games out, so a stage game never changes the
  headline numbers; reports for the other modes say so at the top.
- In ClickHouse, `otel.gambit_moves` has a `mode` column (`''` or `'human'`).
  Dashboards and `make sql` include human games unless you filter on it.
- The Grafana Cloud route (`make up-cloud`) is unchanged and sends human traces too.

### Feedback for the person playing

The person's own moves are graded too, so a beginner learns while they play:

- Each of their moves is graded by the same Stockfish grader, with the same five
  classes (best, good, inaccuracy, mistake, blunder), in the background: the
  board and the agent's turn never wait for it. If the grader fails, only the
  grade is missing.
- After an inaccuracy, mistake or blunder the card under the board shows the move
  Stockfish preferred, a short reason, and how much winning chance the move cost,
  in percent. The reason comes from Stockfish's choice plus plain rules (a piece
  left to be taken, a checkmate missed or allowed, what the better move wins or
  attacks) and, if none applies, the change in the score. That reason needs no model call; the coach below is separate.
- Every move, the person's and the agent's, can be read without chess notation:
  hover, focus or tap a move to see "Knight moves to h3" or "Pawn on e takes the
  knight on d5" (castling, promotion, en passant, check and checkmate included),
  with the squares lit on the board. Grade labels and piece names are explained
  next to where they appear.
- The agent's graded moves get the same better-move note, written about the agent.
- The grade of a human move is not an agent result: it is not written to
  `moves.jsonl`, is not counted in a game's blunders and mistakes, and so never
  reaches `gambit analyze`.
- In traces it is a separate small trace named `chess.human_move` (one per human
  move), with `chess.player.type=human`, `gambit.run.mode=human`, and the grade in
  `chess.human.move.class`, `chess.human.eval.*`. It has no `gen_ai.*` attributes
  and no `chess.move.class`, so dashboards built on the agent's attributes ignore
  it; it is in Tempo like every other trace.
- Each graded human move also writes one small `chess.human_move` log record
  (the same OTLP logs path as the agent's `chess.move` record, with the OTel
  `EventName` and an `event.name` attribute both set), carrying the trace and span
  ID of that move's `chess.human_move` trace, so it can be found in Loki within
  seconds instead of waiting for trace search. Attributes: `chess.game.id`,
  `gambit.run.mode`, `chess.ply`, `chess.move.san`, `chess.player.type=human`,
  `chess.human.move.class`, plus `gambit.player.label` and `gambit.opponent` when
  set. It has no FEN or prompt, never uses `chess.move.class` or the `chess.move`
  name, and is not written when grading fails.

### The coach

For people who have never played chess, a coach (a second model call) talks
in plain words, in addition to the grade and the rule-based reason above.

- After each of the person's moves, good or bad, the coach adds a short comment
  once Stockfish has graded it. **Ask the coach why** on any move, the agent's
  included, explains that move on request (once per move).
- It uses the game's model (the one the model switch picked) through the same
  client, so the mock model gives a canned, clearly mock coach.
- It is grounded, not trusted: the prompt holds only what Stockfish and the
  rules already found (grade, the better move, winning chance lost, the reason),
  with every move written in words. A reply that contains chess notation
  (`Nf3`, `exd5`, `O-O`) is thrown away.
- It is off the critical path. A coach error, timeout (25s) or unreadable
  answer only means no comment; the board and the game never wait for it.
- Its tokens do not count toward ending a game: `--game-token-budget` is checked
  against the agent's tokens only. The coach has its own allowance of half the
  budget (worst case reserved before each call), and when that is spent it just
  stops commenting. `--no-coach` turns it off.
- In traces it is its own agent in the game's `gen_ai.conversation.id`: a
  separate `chess.coach` trace per call holding `invoke_agent coach`
  (`gen_ai.agent.name=coach`, `gambit.coach.kind` = `comment` or `why`,
  `gambit.coach.subject` = `human` or `agent`) and its `chat {model}` span. The
  player's spans keep `chess-agent`. Prompt and answer are captured on the chat
  span under the same `OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT`
  switch. Coach calls are not in the dataset, so `gambit analyze` never sees them.
  The dashboards' decision-latency panels select `invoke_agent chess-agent`.

### Trace links and the Collector

The Collector batches spans (200 ms) before Tempo gets them, and Tempo takes longer to index them for search, so a trace is not there the
instant the move lands. The link therefore appears `--trace-delay` (5s) after the grade,
with a countdown. These things keep it honest:

- **Every trace goes to Tempo** (the `traces/all` pipeline), not a sample, so every
  move's link resolves, good moves included. An earlier design kept only blunders,
  retries, errors and a 10% baseline in the trace UI, which made most links read
  "trace not found". (Grafana Cloud was always unsampled.)
- The default `--trace-url` opens the trace in Grafana Explore on the Tempo datasource,
  over a window around the move's own start time (`{from}`/`{to}` in the template are
  filled with epoch ms, 1h before to 3h after). Tempo only searches blocks inside the
  query's time range, so Explore's default one-hour range would make an older trace
  read "not found". Replayed recordings keep their original timestamps (see
  `collector/replay.yaml`), so their links point at the original time. Tempo may clamp
  the block time of spans far outside its ingestion slack to the ingestion time (not
  verified here); if a replayed link reads "not found", widen the range in Explore to
  include today. Old recordings are also dropped once past the retention below.
- Tempo stores traces on the `tempo` named volume, so they survive `make down` and
  restarts (`docker compose down -v` deletes them; blocks are kept 90 days, set by `block_retention` in `deploy/tempo/tempo.yaml`; raise it, e.g. to `8760h`, to keep replay recordings longer).

### API

The page is a thin client over a small API, so a rehearsal can also be scripted:

| | |
|---|---|
| `POST /api/live/new` `{"human_color":"white","script":["e4"],"model":"luna-6"}` | start a game (abandons a running one, or 409 with `--exclusive`; 429 with `Retry-After` over the game limits; `model` only with `--models`, or `"stockfish"` to play Stockfish, 400 if the server does not offer it, 503 if it will not start); returns `{"id"}` |
| `POST /api/live/move` `{"id","move"}` | the human's move, UCI (`e2e4`, `e7e8q`) or SAN; 422 if illegal, 409 if it is not their turn |
| `POST /api/live/resign` `{"id"}` | |
| `POST /api/live/coach` `{"id","ply"}` | "Ask the coach why" on any graded move; the answer is a `coach_comment` event (404 coach off or no such move, 409 not graded yet or coach budget used, 429 busy) |
| `GET /api/live/events?id=` | server-sent events: `game_started`, `human_turn`, `human_moved`, `agent_thinking`, `agent_progress`, `agent_moved`, `human_graded`, `agent_graded`, `coach_thinking`, `coach_comment`, `coach_unavailable`, `game_over`, `game_saved`, `notice`, `error` |
| `GET /api/live/state?id=` | the whole event log as JSON |

`agent_moved` carries the move's totals (`latency_ms`, `chat_calls`, `tool_calls`,
token counts, `reasoning`, `trace_id`) and, when tracing is on, `spans`: the
move's real spans, captured in-process as the agent creates them (not queried
from the trace backend, nothing synthesised), so a client that cannot reach the
trace backend can still draw the waterfall. It is an array of at most 50 spans,
parents before children:

```json
"spans": [
  {"name": "chess.move", "parent": -1, "start_ms": 0, "dur_ms": 812.4, "open": true},
  {"name": "invoke_agent chess-agent", "parent": 0, "start_ms": 0.1, "dur_ms": 811.9, "attrs": {"gen_ai.request.model": "claude-haiku-5-5"}},
  {"name": "chat claude-haiku-5-5", "parent": 1, "start_ms": 0.3, "dur_ms": 420.0, "attrs": {"gen_ai.operation.name": "chat", "gen_ai.usage.input_tokens": 1180, "gen_ai.usage.output_tokens": 64}}
]
```

`parent` is the index of the parent in the same array (`-1` for the root).
`start_ms` is the offset from the first span's start and `dur_ms` the duration.
`error` is `true` for a span with error status. `open` is `true` for a span that
has not ended yet: the `chess.move` root stays open until the move is graded, so
its `dur_ms` is the time elapsed when the event was sent (the evaluation span
comes later and is not in the array). `attrs` is a short allow-list for display
(`gen_ai.operation.name`, `gen_ai.request.model`, `gen_ai.response.model`,
`gen_ai.tool.name`, token counts, `gen_ai.response.finish_reasons`, `error.type`,
`chess.move.uci`), strings cut at 64 characters; prompt and message content is
never included. The field is additive and absent when `OTEL_SDK_DISABLED=true`.
A Stockfish move has it too (`chess.move` and `chess.engine_move`). Saved game files (`data/`) do not carry
it: the spans stay in the trace backend, found by `trace_id`.

POSTs must be same-origin JSON: a page on another origin cannot start games on
the stage laptop. Serve on `localhost` (the default), not on a shared network.

## Where `gen_ai.*` held up, and where it didn't

What I ran into while building this. Check each point against the semconv
version you present; these conventions are moving.

**Held up**
- `chat {model}` spans with request model, response model, usage tokens and
  finish reasons map cleanly onto the OpenAI-compatible response shape.
- `invoke_agent` / `execute_tool` give the agent loop a readable tree.
- `gen_ai.conversation.id` is a natural way to tie per-move traces into a game.
- Opt-in content capture (`gen_ai.input.messages` / `gen_ai.output.messages`,
  parts format) is what makes the blunder trace explainable on stage.

**Gaps**
- **No outcome on the span.** The label arrives after `invoke_agent` has
  ended. `gen_ai.evaluation.result` fits Stockfish's grade exactly, but it is an
  event: we emit it with the ended `invoke_agent` span's IDs, and the span
  itself never learns the outcome. So a root span still carries the label, and
  spanmetrics cannot slice *decision* latency by move class; you have to join
  in the backend.
- **Reasoning tokens** now have a key, `gen_ai.usage.reasoning.output_tokens`
  (it replaced our `gambit.usage.reasoning_tokens`), but only on the chat span:
  the `invoke_agent` span has no reasoning-token total.
- **The conventions moved repositories.** They now live in
  [semantic-conventions-genai](https://github.com/open-telemetry/semantic-conventions-genai);
  the gen-ai pages in the main repo are stubs that point there. On the way,
  `gen_ai.client.token.usage` was replaced by `gen_ai.client.inference.usage.*`
  counters, and `gen_ai.client.operation.duration` became "do not use for
  inference": model calls report `gen_ai.client.inference.duration` instead.
- **Invalid agent output** has no convention. "The model answered, but with an
  illegal action" is modeled as `chess.validate_move` spans with
  `error.type=illegal_move` plus a retry count.
- **`gen_ai.response.finish_reasons` is an array.** It's awkward as a metrics
  dimension, and it lands in ClickHouse as a serialized string (the SQL uses
  `position(...)` to find `length`).
- **Churn.** `gen_ai.system` became `gen_ai.provider.name`. All keys live in
  `internal/semconv/attrs.go`, so a rename is a one-file change.
- **Content capture is heavy.** Full prompts on every span are large and
  potentially sensitive; in production you'd keep them only on the analysis path.

## Repo layout

```
cmd/gambit/              CLI: play, analyze, serve (replay + human mode), extract-traces
internal/agent/          the LLM player: prompts, tools, retries, validation spans
internal/llm/            OpenAI-compatible client, gen_ai instrumentation, mock model
internal/engine/         minimal UCI client for Stockfish
internal/game/           game runner, trace shape, grading and classification, opponents, human-mode sessions
internal/analysis/       features, logistic regression, AUC + bootstrap, report
internal/web/            stage UI (embedded pages: replay and human mode) and the live API
internal/semconv/        every attribute key in one place
internal/otlpjson/       cut one game's traces out of a recording
collector/               Collector pipeline + replay config
deploy/                  Prometheus, Grafana (datasources, dashboard), ClickHouse init
deploy/gcp/              the cloud play deployment: compose override, Caddy, passcodes, VM scripts, runbook
sql/correlation.sql      the label ⨝ trace join in pure SQL
```

## Telemetry configuration

Standard OTel environment variables apply: `OTEL_EXPORTER_OTLP_ENDPOINT`
(default `http://localhost:4317`), `OTEL_SERVICE_NAME` (default `chess-agent`),
`OTEL_RESOURCE_ATTRIBUTES`, `OTEL_SDK_DISABLED`, and
`OTEL_INSTRUMENTATION_GENAI_CAPTURE_CONTENT` for prompt/completion capture. It
takes the values the GenAI conventions define: `NO_CONTENT` (the default),
`SPAN_ONLY`, `EVENT_ONLY` or `SPAN_AND_EVENT`. The Makefile and the Compose
files default to `SPAN_AND_EVENT`. The older
`OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` is still read when the new
variable is not set: `true` means `SPAN_AND_EVENT`, and `false` still turns
capture off under `make` and Compose. If both are set, the new one wins.

Traces, metrics and logs all go to the same OTLP endpoint. To send traces only
(for a Collector without metrics or logs pipelines), set
`OTEL_METRICS_EXPORTER=none` and/or `OTEL_LOGS_EXPORTER=none`.

Content capture covers every opt-in key: `gen_ai.system_instructions`,
`gen_ai.input.messages`, `gen_ai.output.messages` (including `reasoning` parts
when the server returns visible reasoning), `gen_ai.tool.definitions`,
`gen_ai.tool.call.arguments` and `gen_ai.tool.call.result`, plus the
`gen_ai.client.inference.operation.details` event. With it off, none of them
are recorded.

### The `chess.move` log record (human games)

For every graded agent move in a human game (`gambit.run.mode=human`, or
`human-stockfish` for a Stockfish opponent's move) the game
writes one small log record through the same OTLP logs path as the GenAI
events, so a watcher (the talk deck's live play slide) can spot a new move in
Loki within a few seconds. Trace search takes 20 to 30 seconds to find a new
trace; fetching a trace by its ID is much quicker, so the record carries the
trace ID to load it by.

- Name: the OTel `EventName` is `chess.move`, and the same value is also set as
  an `event.name` attribute, in case Loki ingestion does not keep the
  `EventName` field. Select on either. (Not yet checked against a real Loki.)
- Resource: the same `service.name` and resource as the `chess.move` traces.
- Attributes: `gambit.player.label`, `gambit.run.mode` (`human`, or
  `human-stockfish`), `gambit.opponent` (`stockfish` only; absent for the AI),
  `chess.game.id`, `chess.ply`, `chess.move.san`, `chess.move.class`
  (`best`, `good`, `inaccuracy`, `mistake` or `blunder`) and
  `chess.move.latency_ms` (how long the agent took to decide).
- Trace context: the record's trace ID and span ID are those of the move's
  `chess.move` root span, so Loki stores `trace_id` and `span_id`.
- Emitted once the engine has graded the move. It never holds prompt text,
  reasoning or FEN history, and batch (non-human) games do not write it.

To get the record and its trace out quickly, the game server's batch exporters
flush every 500 ms (traces) and 1 s (logs), and the Collector's `batch`
processor waits at most 200 ms.

## Licence

The code in this repository is licensed under the [Apache License 2.0](LICENSE).

The recorded data and the datasets built from this project are published
separately under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/):
see [gambit-data](https://github.com/nicolevanderhoeven/gambit-data) and the
[Hugging Face dataset](https://huggingface.co/datasets/nicolevdh/observability-gambit).
