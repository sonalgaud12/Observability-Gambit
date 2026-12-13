// Package game runs agent-vs-engine games, grades every agent move, and emits
// one trace per agent move.
//
// Trace shape (one trace per agent move, tied together by gen_ai.conversation.id):
//
//	chess.move                       root: chess.* context + the label (for tail sampling)
//	├── invoke_agent chess-agent     the decision; its duration is the latency feature
//	│   ├── chat {model}             gen_ai.* attributes, tokens, finish reason
//	│   ├── execute_tool threats     optional tool calls
//	│   ├── chess.validate_move      illegal? -> another chat span follows
//	│   └── ...
//	└── chess.evaluate               Stockfish grading at fixed depth (label only)
//
// The grade is also emitted as a gen_ai.evaluation.result event (a log
// record) correlated with the invoke_agent span. The grade only exists after
// that span has ended, and the conventions have no way to put an outcome back
// onto an ended span: the event, carrying the span's IDs, is the closest fit.
package game

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/notnil/chess"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"

	"github.com/sonalgaud12/observability-gambit/internal/agent"
	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/engine"
	"github.com/sonalgaud12/observability-gambit/internal/llm"
	sc "github.com/sonalgaud12/observability-gambit/internal/semconv"
	"github.com/sonalgaud12/observability-gambit/internal/telemetry"
)

const instrumentationName = "github.com/sonalgaud12/observability-gambit/internal/game"

// Config for a batch of games.
type Config struct {
	Agent          agent.Config
	NewClient      func(seed int64, brain llm.Brain) llm.Client // returns an instrumented client
	MockBrainSkill int                                          // Stockfish "Skill Level" for the mock's brain; <0 disables
	StockfishPath  string
	Opponent       string // "stockfish" or "random"
	OpponentElo    int
	OpponentMoveMS int
	GraderDepth    int
	MaxPlies       int
	Seed           int64
	Writer         *dataset.Writer
	KeepReasoning  bool
	// Grader, if set, labels moves instead of a Stockfish started from
	// StockfishPath. For tests and rehearsal without an engine installed.
	Grader MoveGrader
}

// Run plays n games using `parallel` workers.
func Run(ctx context.Context, cfg Config, n, parallel int) error {
	if parallel < 1 {
		parallel = 1
	}
	jobs := make(chan int)
	errs := make(chan error, parallel)
	var done atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			p, err := newPlayer(cfg, w)
			if err != nil {
				errs <- err
				for range jobs { // drain so the producer never blocks
				}
				return
			}
			defer p.close()
			for i := range jobs {
				if err := p.play(ctx, i); err != nil {
					if ctx.Err() != nil {
						return
					}
					log.Printf("game %d failed: %v", i, err)
					continue
				}
				log.Printf("[%d/%d] games done", done.Add(1), n)
			}
		}(w)
	}

feed:
	for i := 0; i < n; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	close(errs)
	for err := range errs {
		return err
	}
	return ctx.Err()
}

type player struct {
	cfg      Config
	opponent Opponent
	grader   MoveGrader
	brain    *engine.Engine
	tracer   trace.Tracer
	genai    *telemetry.GenAI
	worker   int
}

// newPlayer starts everything a batch worker needs: the grader, the mock's
// brain, and the opponent.
func newPlayer(cfg Config, worker int) (*player, error) {
	p, err := newGradingPlayer(cfg, worker)
	if err != nil {
		return nil, err
	}
	switch cfg.Opponent {
	case "stockfish":
		o, err := newEngineOpponent(cfg.StockfishPath, cfg.OpponentElo, cfg.OpponentMoveMS)
		if err != nil {
			p.close()
			return nil, err
		}
		p.opponent = o
	default:
		p.opponent = &randomOpponent{rng: rand.New(rand.NewSource(cfg.Seed + int64(worker)*7919))}
	}
	return p, nil
}

// newGradingPlayer starts the grader and, for the mock model, its brain. It
// has no opponent: the caller sets one (batch games) or supplies it per game
// (live games).
func newGradingPlayer(cfg Config, worker int) (*player, error) {
	p := &player{cfg: cfg, tracer: otel.Tracer(instrumentationName), genai: telemetry.NewGenAI(instrumentationName), worker: worker}

	if cfg.Grader != nil {
		p.grader = cfg.Grader
	} else {
		g, err := engine.Start(cfg.StockfishPath, map[string]string{"Threads": "1", "Hash": "64"})
		if err != nil {
			return nil, err
		}
		p.grader = &Grader{Eng: g, Depth: cfg.GraderDepth}
	}

	if cfg.MockBrainSkill >= 0 {
		b, err := engine.Start(cfg.StockfishPath, map[string]string{"Threads": "1", "Hash": "16", "Skill Level": strconv.Itoa(cfg.MockBrainSkill)})
		if err != nil {
			p.grader.Close()
			return nil, err
		}
		p.brain = b
	}
	return p, nil
}

func (p *player) close() {
	p.grader.Close()
	if p.brain != nil {
		p.brain.Close()
	}
	if p.opponent != nil {
		p.opponent.Close()
	}
}

func (p *player) play(ctx context.Context, idx int) error {
	seed := p.cfg.Seed + int64(idx)*104729
	var brain llm.Brain
	if p.brain != nil {
		brain = engineBrain{p.brain}
	}
	client := p.cfg.NewClient(seed, brain)
	ag := agent.New(p.cfg.Agent, client, seed)

	gameID := fmt.Sprintf("g%s-%04d", time.Now().UTC().Format("20060102T150405"), idx)
	agentColor := chess.White
	if idx%2 == 1 {
		agentColor = chess.Black
	}
	if err := p.grader.NewGame(); err != nil {
		return err
	}
	if err := p.opponent.NewGame(); err != nil {
		return err
	}

	g := chess.NewGame()
	var moves []dataset.MoveRecord
	started := time.Now().UTC()

	for g.Outcome() == chess.NoOutcome && len(g.Moves()) < p.cfg.MaxPlies {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if g.Position().Turn() == agentColor {
			rec, err := p.agentMove(ctx, g, ag, client.Provider(), gameID)
			if err != nil {
				return err
			}
			moves = append(moves, rec)
		} else if err := p.opponentMove(ctx, g); err != nil {
			return err
		}
	}

	res := dataset.GameRecord{
		GameID: gameID, Provider: client.Provider(), Model: p.cfg.Agent.Model,
		AgentColor: colorName(agentColor), OpponentElo: p.cfg.OpponentElo,
		Result: g.Outcome().String(), Method: g.Method().String(), Plies: len(g.Moves()),
		PGN: g.String(), StartedAt: started.Format(time.RFC3339),
	}
	if p.cfg.Opponent != "stockfish" {
		res.OpponentElo = 0
	}
	if g.Outcome() == chess.NoOutcome {
		res.Method = "MaxPlies"
	}
	res.Blunders, res.Mistakes = tally(moves)
	log.Printf("game %s: agent=%s result=%s (%s) plies=%d blunders=%d mistakes=%d",
		gameID, res.AgentColor, res.Result, res.Method, res.Plies, res.Blunders, res.Mistakes)
	return p.cfg.Writer.WriteGame(res, moves)
}

// agentMove plays one agent move in a batch game: decide, then grade.
func (p *player) agentMove(ctx context.Context, g *chess.Game, ag *agent.Agent, provider, gameID string) (dataset.MoveRecord, error) {
	pm, err := p.decide(ctx, g, ag, provider, gameID, moveOpts{})
	if err != nil {
		return dataset.MoveRecord{}, err
	}
	return pm.finish()
}

// moveOpts tunes one agent move. The zero value is a plain batch move.
type moveOpts struct {
	mode   string // "" for engine games, dataset.ModeHuman for human games
	model  string // overrides the config's model name (live games with a model choice)
	player string // human games: label of who is playing (gambit.player.label)
	// opponent is "stockfish" when the move is Stockfish's instead of the AI
	// agent's (see decideEngine). It is "" for the agent.
	opponent string
	timeout  time.Duration // hard cap on the decision; 0 = none
	started  func(traceID string)
	decided  func(d decision)
}

// decision is what a live session learns the moment the agent has chosen,
// before the engine has graded the move.
type decision struct {
	Ply, MoveNumber, LegalMoves int
	Color                       string
	SAN, UCI, FENAfter, TraceID string
	Explain                     MoveText
	Latency                     time.Duration
	Stats                       agent.Stats
}

// pendingMove is a decided move whose trace is still open, waiting for its
// grade. Batch games grade it at once; live games grade it in the background
// so the board is not held up by the engine.
type pendingMove struct {
	p      *player
	ctx    context.Context // carries the open root span
	root   trace.Span
	agent  trace.SpanContext // the ended invoke_agent span, for the evaluation event
	before *chess.Position
	after  *chess.Game // a snapshot: the live game moves on while this is graded
	mv     *chess.Move

	gameID, provider, model, mode string
	playerLabel                   string // human games: gambit.player.label
	opponent                      string // "stockfish" for an engine move, "" for the agent
	ply, moveNo, legal            int
	inCheck                       bool
	material                      int
	san, uci                      string
	st                            agent.Stats
	latency                       time.Duration
	grade                         Grade // set by finish
}

// decide starts the move's trace, asks the agent, and plays the chosen move on
// g. The root span stays open until finish.
func (p *player) decide(ctx context.Context, g *chess.Game, ag *agent.Agent, provider, gameID string, o moveOpts) (*pendingMove, error) {
	before := g.Position()
	model := o.model
	if model == "" {
		model = p.cfg.Agent.Model
	}
	ply := len(g.Moves()) + 1
	moveNo := (ply + 1) / 2
	legal := before.ValidMoves()
	inCheck := lastMoveChecks(g)
	material := materialBalance(before, before.Turn())

	ctx = telemetry.WithConversationID(ctx, gameID)
	ctx, root := p.tracer.Start(ctx, "chess.move", trace.WithAttributes(
		sc.GenAIConversationID.String(gameID),
		sc.ChessGameID.String(gameID),
		sc.ChessPly.Int(ply),
		sc.ChessMoveNumber.Int(moveNo),
		sc.ChessColor.String(colorName(before.Turn())),
		sc.ChessFEN.String(before.String()),
		sc.ChessLegalMoveCount.Int(len(legal)),
		sc.ChessInCheck.Bool(inCheck),
		sc.ChessMaterialBalance.Int(material),
		sc.GenAIRequestModel.String(model),
	))
	if provider == "mock" {
		root.SetAttributes(sc.GambitMock.Bool(true))
	}
	if o.mode != "" {
		root.SetAttributes(sc.GambitRunMode.String(o.mode))
	}
	if humanMode(o.mode) {
		root.SetAttributes(sc.ChessOpponentType.String("human"))
	}
	if o.player != "" {
		root.SetAttributes(sc.GambitPlayerLabel.String(o.player))
	}
	if o.started != nil {
		o.started(root.SpanContext().TraceID().String())
	}

	// --- the decision ---
	actx, span := p.tracer.Start(ctx, sc.OpInvokeAgent+" "+agent.Name, trace.WithAttributes(append([]attribute.KeyValue{
		sc.GenAIOperationName.String(sc.OpInvokeAgent),
		sc.GenAIAgentName.String(agent.Name),
		sc.GenAIProviderName.String(provider),
		sc.GenAIRequestModel.String(model),
		sc.GenAIConversationID.String(gameID),
	}, ag.SpanAttrs()...)...))
	if o.mode != "" {
		// Also on the decision span, which reaches the Collector before the
		// root does, so a tail sampler can already see the mode.
		span.SetAttributes(sc.GambitRunMode.String(o.mode))
	}
	if o.player != "" {
		span.SetAttributes(sc.GambitPlayerLabel.String(o.player))
	}
	dctx := actx
	if o.timeout > 0 {
		var cancel context.CancelFunc
		dctx, cancel = context.WithTimeout(actx, o.timeout)
		defer cancel()
	}
	start := time.Now()
	mv, st, err := ag.Choose(dctx, g)
	latency := time.Since(start)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(sc.ErrorType.String("_OTHER"))
		p.genai.Exception(actx, sc.EventInvokeAgentException, fmt.Sprintf("%T", err), err)
		p.genai.AgentDone(actx, agent.Name, model, "_OTHER", latency, st.ChatCalls, ag.MetricToolCalls(st))
		span.End()
		root.End()
		return nil, err
	}
	san := chess.AlgebraicNotation{}.Encode(before, mv)
	uci := chess.UCINotation{}.Encode(before, mv)
	span.SetAttributes(st.Attrs()...)
	span.SetAttributes(sc.ChessMoveSAN.String(san), sc.ChessMoveUCI.String(uci))
	switch {
	case st.TimedOut:
		span.SetStatus(codes.Error, "decision timed out; played a random legal move")
		span.SetAttributes(sc.ErrorType.String("timeout"))
	case st.Fallback:
		span.SetStatus(codes.Error, "fell back to a random legal move")
		span.SetAttributes(sc.ErrorType.String("fallback_move"))
	}
	errType := ""
	switch {
	case st.TimedOut:
		errType = "timeout"
	case st.Fallback:
		errType = "fallback_move"
	}
	p.genai.AgentDone(actx, agent.Name, model, errType, latency, st.ChatCalls, ag.MetricToolCalls(st))
	agentSpan := span.SpanContext()
	span.End()

	if err := g.Move(mv); err != nil {
		root.End()
		return nil, fmt.Errorf("apply %s: %w", san, err)
	}
	pm := &pendingMove{
		p: p, ctx: ctx, root: root, agent: agentSpan, before: before, after: g.Clone(), mv: mv,
		gameID: gameID, provider: provider, model: model, mode: o.mode, playerLabel: o.player,
		ply: ply, moveNo: moveNo, legal: len(legal), inCheck: inCheck, material: material,
		san: san, uci: uci, st: st, latency: latency,
	}
	if o.decided != nil {
		o.decided(decision{
			Ply: ply, MoveNumber: moveNo, LegalMoves: len(legal), Color: colorName(before.Turn()),
			SAN: san, UCI: uci, FENAfter: pm.after.Position().String(), Explain: Describe(before, mv),
			TraceID: root.SpanContext().TraceID().String(), Latency: latency, Stats: st,
		})
	}
	return pm, nil
}

// humanMode reports whether a person is playing the other side: against the
// AI agent (dataset.ModeHuman) or against Stockfish (dataset.ModeHumanStockfish).
func humanMode(mode string) bool {
	return mode == dataset.ModeHuman || mode == dataset.ModeHumanStockfish
}

// Stockfish opponent strength, for human games. UCI_Elo cannot go below 1320
// or above 3190; the default matches the AI opponent's setting in batch runs.
const (
	MinStockfishElo     = 1320
	MaxStockfishElo     = 3190
	DefaultStockfishElo = 1400
	// DefaultStockfishMoveMS is the think time per move; MaxStockfishMoveMS caps
	// what a config may ask for, so one game cannot hold the engine for long.
	DefaultStockfishMoveMS = 100
	MaxStockfishMoveMS     = 5000
)

// ClampStockfishStrength returns elo and think time within the supported
// range; 0 (or less) means the default. A human game never plays at full
// strength: this mode is for beginners.
func ClampStockfishStrength(elo, moveMS int) (int, int) {
	switch {
	case elo <= 0:
		elo = DefaultStockfishElo
	case elo < MinStockfishElo:
		elo = MinStockfishElo
	case elo > MaxStockfishElo:
		elo = MaxStockfishElo
	}
	switch {
	case moveMS <= 0:
		moveMS = DefaultStockfishMoveMS
	case moveMS > MaxStockfishMoveMS:
		moveMS = MaxStockfishMoveMS
	}
	return elo, moveMS
}

// newEngineOpponent starts a Stockfish limited to elo (when elo > 0).
func newEngineOpponent(path string, elo, moveMS int) (*engineOpponent, error) {
	opts := map[string]string{"Threads": "1", "Hash": "16"}
	if elo > 0 {
		opts["UCI_LimitStrength"] = "true"
		opts["UCI_Elo"] = strconv.Itoa(elo)
	}
	e, err := engine.Start(path, opts)
	if err != nil {
		return nil, err
	}
	return &engineOpponent{eng: e, moveMS: moveMS, elo: elo}, nil
}

// engineMoveTimeout bounds one Stockfish move, whatever the think time asks.
const engineMoveTimeout = 15 * time.Second

// decideEngine is decide for a game against Stockfish: the opponent plays the
// agent's side, so there is no model, no invoke_agent or chat span, no token
// and no gen_ai.* attribute. The trace is still a chess.move root (so it is
// graded and found like any other move) holding a chess.engine_move span for
// the engine's choice; finish adds the chess.evaluate sibling.
func (p *player) decideEngine(ctx context.Context, g *chess.Game, opp Opponent, gameID string, o moveOpts) (*pendingMove, error) {
	before := g.Position()
	ply := len(g.Moves()) + 1
	moveNo := (ply + 1) / 2
	legal := before.ValidMoves()
	inCheck := lastMoveChecks(g)
	material := materialBalance(before, before.Turn())

	ctx, root := p.tracer.Start(ctx, "chess.move", trace.WithAttributes(
		sc.ChessGameID.String(gameID),
		sc.ChessPly.Int(ply),
		sc.ChessMoveNumber.Int(moveNo),
		sc.ChessColor.String(colorName(before.Turn())),
		sc.ChessFEN.String(before.String()),
		sc.ChessLegalMoveCount.Int(len(legal)),
		sc.ChessInCheck.Bool(inCheck),
		sc.ChessMaterialBalance.Int(material),
		sc.GambitOpponent.String(o.opponent),
		sc.ChessOpponentType.String("human"),
	))
	if o.mode != "" {
		root.SetAttributes(sc.GambitRunMode.String(o.mode))
	}
	if o.player != "" {
		root.SetAttributes(sc.GambitPlayerLabel.String(o.player))
	}
	if o.started != nil {
		o.started(root.SpanContext().TraceID().String())
	}

	ectx, span := p.tracer.Start(ctx, sc.OpEngineMove, trace.WithAttributes(
		sc.GambitOpponent.String(o.opponent),
		sc.ChessGameID.String(gameID),
		sc.ChessPly.Int(ply),
	))
	if eo, ok := opp.(*engineOpponent); ok {
		span.SetAttributes(sc.ChessOpponentElo.Int(eo.elo), sc.ChessEngineMoveTimeMS.Int(eo.moveMS))
	}
	if o.mode != "" {
		span.SetAttributes(sc.GambitRunMode.String(o.mode))
	}
	if o.player != "" {
		span.SetAttributes(sc.GambitPlayerLabel.String(o.player))
	}
	mctx, cancel := context.WithTimeout(ectx, engineMoveTimeout)
	defer cancel()
	start := time.Now()
	mv, err := opp.Move(mctx, g)
	latency := time.Since(start)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		root.RecordError(err)
		root.SetStatus(codes.Error, err.Error())
		root.End()
		return nil, err
	}
	san := chess.AlgebraicNotation{}.Encode(before, mv)
	uci := chess.UCINotation{}.Encode(before, mv)
	span.SetAttributes(sc.ChessMoveSAN.String(san), sc.ChessMoveUCI.String(uci))
	span.End()

	if err := g.Move(mv); err != nil {
		root.End()
		return nil, fmt.Errorf("apply %s: %w", san, err)
	}
	pm := &pendingMove{
		p: p, ctx: ctx, root: root, before: before, after: g.Clone(), mv: mv,
		gameID: gameID, provider: "stockfish", model: "stockfish", mode: o.mode, playerLabel: o.player, opponent: o.opponent,
		ply: ply, moveNo: moveNo, legal: len(legal), inCheck: inCheck, material: material,
		san: san, uci: uci, latency: latency,
	}
	if o.decided != nil {
		o.decided(decision{
			Ply: ply, MoveNumber: moveNo, LegalMoves: len(legal), Color: colorName(before.Turn()),
			SAN: san, UCI: uci, FENAfter: pm.after.Position().String(), Explain: Describe(before, mv),
			TraceID: root.SpanContext().TraceID().String(), Latency: latency,
		})
	}
	return pm, nil
}

// finish grades the move, completes the root span, and returns the dataset row.
func (pm *pendingMove) finish() (dataset.MoveRecord, error) {
	p, st, before := pm.p, pm.st, pm.before
	defer pm.root.End()

	// --- the label ---
	ectx, ev := p.tracer.Start(pm.ctx, "chess.evaluate", trace.WithAttributes(sc.ChessEngineDepth.Int(p.cfg.GraderDepth)))
	gr, err := p.grader.Grade(ectx, before, pm.mv, pm.after)
	if err != nil {
		ev.RecordError(err)
		ev.SetStatus(codes.Error, err.Error())
		ev.End()
		pm.root.RecordError(err)
		pm.root.SetStatus(codes.Error, err.Error())
		return dataset.MoveRecord{}, err
	}
	ev.SetAttributes(
		sc.ChessCPLoss.Int(gr.CPLoss),
		sc.ChessWinChanceDrop.Float64(gr.WinChanceDrop),
		sc.ChessMoveClass.String(gr.Class),
		sc.ChessBestMove.String(gr.BestMove),
	)
	ev.End()
	pm.grade = gr
	pm.emitEvaluation(gr)
	pm.emitMoveLog(gr)

	pm.root.SetAttributes(
		sc.ChessMoveSAN.String(pm.san),
		sc.ChessMoveUCI.String(pm.uci),
		sc.ChessEvalBeforeCP.Int(gr.EvalBeforeCP),
		sc.ChessEvalAfterCP.Int(gr.EvalAfterCP),
		sc.ChessCPLoss.Int(gr.CPLoss),
		sc.ChessWinChanceDrop.Float64(gr.WinChanceDrop),
		sc.ChessMoveClass.String(gr.Class),
		sc.ChessBestMove.String(gr.BestMove),
	)
	if pm.opponent == "" {
		// Agent-only facts: a Stockfish move has no retries and no fallback.
		pm.root.SetAttributes(sc.ChessIllegalAttempts.Int(st.IllegalAttempts), sc.ChessFallback.Bool(st.Fallback))
	}
	if st.TimedOut {
		pm.root.SetAttributes(sc.GambitTimedOut.Bool(true))
	}

	rec := dataset.MoveRecord{
		GameID: pm.gameID, Ply: pm.ply, MoveNumber: pm.moveNo, Color: colorName(before.Turn()),
		Provider: pm.provider, Model: pm.model,
		TraceID:   pm.root.SpanContext().TraceID().String(),
		FENBefore: before.String(), SAN: pm.san, UCI: pm.uci,

		LegalMoveCount: pm.legal, InCheck: pm.inCheck, MaterialBalance: pm.material,

		LatencyMS: float64(pm.latency.Microseconds()) / 1000, ChatCalls: st.ChatCalls,
		InputTokens: st.InputTokens, OutputTokens: st.OutputTokens, ReasoningTokens: st.ReasoningTokens,
		ToolCalls: st.ToolCalls, IllegalAttempts: st.IllegalAttempts,
		FinishLength: st.FinishLength, Fallback: st.Fallback, TimedOut: st.TimedOut, LLMErrors: st.LLMErrors,

		EvalBeforeCP: gr.EvalBeforeCP, EvalAfterCP: gr.EvalAfterCP, CPLoss: gr.CPLoss,
		WinChanceDrop: gr.WinChanceDrop, Class: gr.Class, BestMove: gr.BestMove,
		Mode: pm.mode,
	}
	if p.cfg.KeepReasoning {
		rec.Reasoning = truncate(st.Reasoning, 4000)
	}
	return rec, nil
}

// EvaluationName is the gen_ai.evaluation.name of Stockfish's move grade.
const EvaluationName = "stockfish_move_quality"

// CentipawnEvaluationName is the gen_ai.evaluation.name of the second
// evaluation event, whose score.value is the move's centipawn loss.
const CentipawnEvaluationName = "stockfish_centipawn_loss"

// emitEvaluation records Stockfish's grade as a gen_ai.evaluation.result
// event, correlated with the decision's invoke_agent span (which has ended by
// now) and, when a model answer produced the move, with that answer's
// gen_ai.response.id.
//
// score.value is the drop in winning chances the move caused (0 = best,
// higher = worse, as a fraction of 1); score.label is the grade
// (best | good | inaccuracy | mistake | blunder).
//
// A second event, stockfish_centipawn_loss, carries the centipawn loss as its
// score.value (0 = best, higher = worse), with the same parent and response id.
func (pm *pendingMove) emitEvaluation(gr Grade) {
	if !pm.agent.IsValid() {
		return
	}
	explanation := fmt.Sprintf(
		"Played %s; Stockfish's best was %s at depth %d. Centipawn loss %d, winning chances dropped by %.3f.",
		pm.san, gr.BestMove, pm.p.cfg.GraderDepth, gr.CPLoss, gr.WinChanceDrop)
	attrs := []attribute.KeyValue{
		sc.GenAIEvaluationName.String(EvaluationName),
		sc.GenAIEvaluationScoreValue.Float64(gr.WinChanceDrop),
		sc.GenAIEvaluationScoreLabel.String(gr.Class),
		sc.GenAIEvaluationExplanation.String(explanation),
		// Our own keys, so the event can be read without joining back to the trace.
		sc.ChessGameID.String(pm.gameID),
		sc.ChessPly.Int(pm.ply),
	}
	if pm.st.ResponseID != "" && !pm.st.Fallback {
		attrs = append(attrs, sc.GenAIResponseID.String(pm.st.ResponseID))
	}
	if pm.st.Fallback {
		// The move was random, not the model's: say so, so evaluations of
		// fallback moves can be left out of model-quality views.
		attrs = append(attrs, sc.ChessFallback.Bool(true))
	}
	ctx := trace.ContextWithSpanContext(pm.ctx, pm.agent)
	// The body repeats the explanation so a log viewer shows text, not an empty line.
	pm.p.genai.EventWithBody(ctx, sc.EventEvaluationResult, otellog.SeverityInfo, explanation, attrs...)

	// The centipawn loss as a number of its own. attrs[0..3] are the
	// evaluation keys; the rest (game, ply, response id, fallback) are shared.
	cpExplanation := fmt.Sprintf("Played %s; Stockfish's best was %s at depth %d. Centipawn loss %d.",
		pm.san, gr.BestMove, pm.p.cfg.GraderDepth, gr.CPLoss)
	cpAttrs := append([]attribute.KeyValue{
		sc.GenAIEvaluationName.String(CentipawnEvaluationName),
		sc.GenAIEvaluationScoreValue.Float64(float64(gr.CPLoss)),
		sc.GenAIEvaluationExplanation.String(cpExplanation),
	}, attrs[4:]...)
	pm.p.genai.EventWithBody(ctx, sc.EventEvaluationResult, otellog.SeverityInfo, cpExplanation, cpAttrs...)
}

// emitMoveLog writes the small chess.move log record that lets a watcher spot
// a graded human-game move within seconds, without waiting for trace search to
// index the trace. It takes its trace and span IDs from the open chess.move
// root span, so the record carries the trace ID to load the waterfall by.
// Nothing large or personal goes in it: no prompt, reasoning or FEN.
func (pm *pendingMove) emitMoveLog(gr Grade) {
	if !humanMode(pm.mode) {
		return
	}
	attrs := []attribute.KeyValue{
		// The OTel EventName is set too; the attribute is the belt-and-braces
		// form for a Loki that does not keep EventName.
		sc.EventName.String(sc.EventChessMove),
		sc.ChessGameID.String(pm.gameID),
		sc.GambitRunMode.String(pm.mode),
		sc.ChessPly.Int(pm.ply),
		sc.ChessMoveSAN.String(pm.san),
		sc.ChessMoveClass.String(gr.Class),
		sc.ChessMoveLatencyMS.Float64(float64(pm.latency.Microseconds()) / 1000),
	}
	if pm.playerLabel != "" {
		attrs = append(attrs, sc.GambitPlayerLabel.String(pm.playerLabel))
	}
	if pm.opponent != "" {
		attrs = append(attrs, sc.GambitOpponent.String(pm.opponent))
	}
	pm.p.genai.Event(pm.ctx, sc.EventChessMove, otellog.SeverityInfo, attrs...)
}

func (p *player) opponentMove(ctx context.Context, g *chess.Game) error {
	mv, err := p.opponent.Move(ctx, g)
	if err != nil {
		return err
	}
	return g.Move(mv)
}

// tally counts a game's blunders and mistakes.
func tally(moves []dataset.MoveRecord) (blunders, mistakes int) {
	for _, m := range moves {
		switch m.Class {
		case ClassBlunder:
			blunders++
		case ClassMistake:
			mistakes++
		}
	}
	return
}

// engineBrain adapts a weakened engine to llm.Brain for the mock model.
type engineBrain struct{ e *engine.Engine }

func (b engineBrain) Move(ctx context.Context, fen string) (string, error) {
	r, err := b.e.Search(ctx, fen, "movetime 30")
	return r.BestMove, err
}

var values = map[chess.PieceType]int{chess.Pawn: 1, chess.Knight: 3, chess.Bishop: 3, chess.Rook: 5, chess.Queen: 9}

func materialBalance(pos *chess.Position, side chess.Color) int {
	bal := 0
	for _, pc := range pos.Board().SquareMap() {
		v := values[pc.Type()]
		if pc.Color() == side {
			bal += v
		} else {
			bal -= v
		}
	}
	return bal
}

func lastMoveChecks(g *chess.Game) bool {
	ms := g.Moves()
	return len(ms) > 0 && ms[len(ms)-1].HasTag(chess.Check)
}

func colorName(c chess.Color) string {
	if c == chess.Black {
		return "black"
	}
	return "white"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
