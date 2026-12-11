package game

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/notnil/chess"

	"github.com/sonalgaud12/observability-gambit/internal/agent"
	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/llm"
	"github.com/sonalgaud12/observability-gambit/internal/telemetry"
)

// maxMoveSpans caps the spans in one agent_moved event ("spans": an array of
// telemetry.SpanRecord, parents before children). A move makes roughly 5-20
// (chess.move, invoke_agent, a chat and execute_tool per model round trip,
// chess.validate_move), so the cap only bites on a runaway tool loop; at about
// 250 bytes a span a whole game stays well under the explorer Page's 4 MiB
// result cap. The saved game file (dataset) does not carry spans: they live in
// the trace backend, keyed by trace_id.
const maxMoveSpans = 50

// Human mode: a person plays the agent from the stage UI.
//
// A Live owns the engines (the grader, and the mock model's brain) and runs one
// Session at a time. A session is one game: it publishes an ordered log of
// events ("agent_thinking", "agent_moved", ...) that the UI follows over
// server-sent events. Every agent move is traced exactly like a batch game
// (same spans and attributes, plus gambit.run.mode=human) and graded by the
// grader; the game is appended to the dataset when it ends.

// LiveConfig configures human mode. The embedded Config supplies the model,
// the agent, the grader and the dataset writer; its opponent fields are unused.
type LiveConfig struct {
	Config
	// MoveTimeout is the hard cap on one agent move, retries and tool calls
	// included. When it passes, the agent's decision is cut off and a random
	// legal move is played in its place, flagged in the trace and the UI.
	// 0 means no cap.
	MoveTimeout time.Duration
	// Script is the default scripted opening: the human side's first moves
	// (SAN or UCI). The UI offers them one at a time through the normal move
	// path, so they are validated like any other move.
	Script []string

	// Models is the allow-list of models a player may pick. Empty: the one
	// model in Config.Agent and Config.NewClient. DefaultModel is the ID used
	// when a game does not name one (default: the first).
	Models       []ModelChoice
	DefaultModel string

	// Limits for a shared deployment. The zero value of each is "off", so a
	// laptop behaves exactly as before.
	//
	// Exclusive refuses a new game while another is in progress (ErrGameInProgress)
	// instead of abandoning it. MaxGamesPerHour and MaxGamesPerDay cap how many
	// games may start in a rolling window (ErrRateLimited). IdleTimeout ends a
	// game whose human has not moved for that long, so an abandoned tab frees
	// the slot. GameTokenBudget ends a game once the agent has used that many
	// input+output tokens (checked before each agent move).
	Exclusive       bool
	MaxGamesPerHour int
	MaxGamesPerDay  int
	IdleTimeout     time.Duration
	GameTokenBudget int

	// MaxSpendPerDayUSD refuses new AI games once today's estimated spend
	// (UTC day, priced from each model call's tokens at ModelChoice.Price)
	// reaches it (ErrSpendLimit); 0 = no limit. See spend.go.
	MaxSpendPerDayUSD float64
	// LimitsFile, if set, keeps the game-start counts and today's spend across
	// a restart, so restarting the server does not reset the caps.
	LimitsFile string

	// StockfishOpponent adds Stockfish to the opponents a player may pick
	// (StockfishModelID), next to the AI models. A Stockfish game calls no model: no
	// agent, no coach, no tokens. Its strength comes from the embedded
	// Config's OpponentElo (default 1400, clamped to 1320-3190) and
	// OpponentMoveMS (default 100ms, at most 5s): server config only, never a
	// per-request setting.
	StockfishOpponent bool
	// NewEngineOpponent starts the per-game Stockfish; nil starts the one at
	// Config.StockfishPath. For tests and rehearsal without an engine.
	NewEngineOpponent func(elo, moveMS int) (Opponent, error)

	// NoCoach turns the chess coach off (coach.go). On by default: after each
	// of the human's moves a model call, on the game's model and inside its
	// token budget, comments on the move, and any move can be explained on request.
	NoCoach bool
}

// ModelChoice is one model a player may pick: how it is called and how the
// agent is configured for it.
type ModelChoice struct {
	ID        string       // stable key the UI sends, e.g. "haiku-5.5"
	Label     string       // shown to players
	Agent     agent.Config // Model, Temperature and MaxTokens differ per model
	NewClient func(seed int64, brain llm.Brain) llm.Client
	// Price is the model's list price, for the daily spend limit. Zero: its
	// calls count as free (the offline mock).
	Price Price
}

// ModelInfo is the UI's view of a ModelChoice.
type ModelInfo struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Engine is true for the Stockfish option: no model is called.
	Engine bool `json:"engine,omitempty"`
}

// StockfishModelID is the StartOptions.Model value that picks Stockfish as the
// opponent. It is reserved: no ModelChoice may use it.
const StockfishModelID = "stockfish"

// LiveInfo is the static description of a live setup, for the UI.
type LiveInfo struct {
	Model           string      `json:"model"` // the default model
	Provider        string      `json:"provider"`
	Mock            bool        `json:"mock"`
	MoveTimeoutMS   int64       `json:"move_timeout_ms"`
	Script          []string    `json:"script"`
	Models          []ModelInfo `json:"models"`
	DefaultModel    string      `json:"default_model"`
	Exclusive       bool        `json:"exclusive"`
	IdleTimeoutMS   int64       `json:"idle_timeout_ms"`
	GameTokenBudget int         `json:"game_token_budget"`
	Coach           bool        `json:"coach"`
	// SpendLimitUSD is the daily spend limit (0 = none). Today's total is not
	// shown: the limit alone tells a player why a game may be refused.
	SpendLimitUSD float64 `json:"spend_limit_usd,omitempty"`
}

// StartOptions describe a new game.
type StartOptions struct {
	HumanColor string   // "white" (default) or "black"
	Script     []string // nil: use the configured script; empty non-nil: none
	Model      string   // a ModelChoice ID; "" is the default
	// Player labels who is playing (a passcode label from the front proxy),
	// recorded on the game and on its traces. Not a secret.
	Player string
}

// Errors returned by Start.
var (
	// ErrGameInProgress: Exclusive is set and another game is running.
	ErrGameInProgress = errors.New("a game is already in progress; try again when it ends")
	// ErrRateLimited: MaxGamesPerHour or MaxGamesPerDay is used up. The error
	// wraps this value and says which, and when to retry.
	ErrRateLimited = errors.New("game limit reached")
	// ErrUnknownModel: the model is not on the allow-list.
	ErrUnknownModel = errors.New("unknown model")
	// ErrNoEngineOpponent: Stockfish was picked, but the server does not offer it.
	ErrNoEngineOpponent = errors.New("stockfish opponent is not offered")
	// ErrEngineUnavailable: Stockfish was picked, but it would not start.
	ErrEngineUnavailable = errors.New("stockfish could not be started")
)

// RateLimitError is the error behind ErrRateLimited; RetryAfter is how long
// until the oldest game in the exhausted window ages out.
type RateLimitError struct {
	Limit      int
	Window     string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("%s: %d games per %s are allowed; try again in about %s", ErrRateLimited, e.Limit, e.Window, e.RetryAfter)
}

func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

// Event is one entry in a session's log.
type Event struct {
	ID   int             `json:"id"` // 1-based, contiguous: the SSE event id
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Live runs human games, one at a time.
type Live struct {
	cfg    LiveConfig
	p      *player
	models []modelEntry
	byID   map[string]int

	startMu  sync.Mutex // serialises Start
	mu       sync.Mutex
	sessions map[string]*Session
	order    []string
	cur      *Session
	seq      int
	starts   []time.Time // when recent games started, for the rate limits
	spendDay string      // the UTC day spentUSD counts
	spentUSD float64     // today's estimated model spend
	// saveFailed: the last write of the limits file failed (logged once).
	saveFailed bool
	now        func() time.Time
	onGame     func(dataset.GameRecord, []dataset.MoveRecord)
}

// modelEntry is a ModelChoice plus the provider its client reports.
type modelEntry struct {
	ModelChoice
	provider string
}

const keepSessions = 20

// NewLive starts the engines. It fails fast, so a missing Stockfish shows up
// at launch rather than at the first move on stage.
func NewLive(cfg LiveConfig) (*Live, error) {
	if cfg.MaxPlies <= 0 {
		cfg.MaxPlies = 200
	}
	if cfg.NewClient == nil {
		return nil, errors.New("live: NewClient is required")
	}
	choices := cfg.Models
	if len(choices) == 0 {
		choices = []ModelChoice{{ID: "default", Label: cfg.Agent.Model, Agent: cfg.Agent, NewClient: cfg.NewClient}}
	}
	cfg.OpponentElo, cfg.OpponentMoveMS = ClampStockfishStrength(cfg.OpponentElo, cfg.OpponentMoveMS)
	l := &Live{cfg: cfg, byID: map[string]int{}, sessions: map[string]*Session{}, now: time.Now}
	for _, c := range choices {
		if c.ID == "" || c.NewClient == nil {
			return nil, errors.New("live: a model choice needs an ID and NewClient")
		}
		if c.ID == StockfishModelID {
			return nil, fmt.Errorf("live: model ID %q is reserved for the Stockfish opponent", c.ID)
		}
		if _, dup := l.byID[c.ID]; dup {
			return nil, fmt.Errorf("live: model %q listed twice", c.ID)
		}
		l.byID[c.ID] = len(l.models)
		l.models = append(l.models, modelEntry{ModelChoice: c, provider: c.NewClient(cfg.Seed, nil).Provider()})
	}
	if cfg.DefaultModel == "" {
		l.cfg.DefaultModel = l.models[0].ID
	} else if _, ok := l.byID[cfg.DefaultModel]; !ok {
		return nil, fmt.Errorf("live: default model %q is not in the allow-list", cfg.DefaultModel)
	}
	p, err := newGradingPlayer(cfg.Config, 0)
	if err != nil {
		return nil, err
	}
	l.p = p
	l.loadLimits()
	return l, nil
}

// Info describes the setup.
func (l *Live) Info() LiveInfo {
	d := l.models[l.byID[l.cfg.DefaultModel]]
	info := LiveInfo{
		Model: d.Agent.Model, Provider: d.provider, Mock: d.provider == "mock",
		MoveTimeoutMS: l.cfg.MoveTimeout.Milliseconds(), Script: l.cfg.Script,
		DefaultModel: l.cfg.DefaultModel, Exclusive: l.cfg.Exclusive,
		IdleTimeoutMS: l.cfg.IdleTimeout.Milliseconds(), GameTokenBudget: l.cfg.GameTokenBudget,
		Coach: !l.cfg.NoCoach, SpendLimitUSD: l.cfg.MaxSpendPerDayUSD,
	}
	for _, m := range l.models {
		info.Models = append(info.Models, ModelInfo{ID: m.ID, Label: m.Label, Model: m.Agent.Model, Provider: m.provider})
	}
	if l.cfg.StockfishOpponent {
		sf := l.stockfishEntry()
		info.Models = append(info.Models, ModelInfo{ID: sf.ID, Label: sf.Label, Model: sf.Agent.Model, Provider: sf.provider, Engine: true})
	}
	return info
}

// stockfishEntry describes the Stockfish option like a model, for the UI and
// the session's records. It has no NewClient: nothing is ever called.
func (l *Live) stockfishEntry() modelEntry {
	return modelEntry{
		ModelChoice: ModelChoice{
			ID:    StockfishModelID,
			Label: fmt.Sprintf("Stockfish (about %d Elo)", l.cfg.OpponentElo),
			Agent: agent.Config{Model: fmt.Sprintf("stockfish-%d", l.cfg.OpponentElo)},
		},
		provider: "stockfish",
	}
}

// newEngineOpponent starts the Stockfish for one game.
func (l *Live) newEngineOpponent() (Opponent, error) {
	if l.cfg.NewEngineOpponent != nil {
		return l.cfg.NewEngineOpponent(l.cfg.OpponentElo, l.cfg.OpponentMoveMS)
	}
	return newEngineOpponent(l.cfg.StockfishPath, l.cfg.OpponentElo, l.cfg.OpponentMoveMS)
}

// Healthy reports whether the engines are up (for /healthz).
func (l *Live) Healthy() bool { return l.p != nil && l.p.grader != nil }

// rateLimit checks the rolling-window limits and, when they allow a game,
// records its start. The caller holds l.mu.
func (l *Live) rateLimit() error {
	now := l.now()
	cut := now.Add(-24 * time.Hour)
	keep := l.starts[:0]
	for _, t := range l.starts {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	l.starts = keep
	check := func(limit int, window time.Duration, name string) error {
		if limit <= 0 {
			return nil
		}
		var n int
		var oldest time.Time
		for _, t := range l.starts {
			if t.After(now.Add(-window)) {
				if n == 0 {
					oldest = t
				}
				n++
			}
		}
		if n >= limit {
			wait := oldest.Add(window).Sub(now).Round(time.Minute)
			if wait < time.Minute {
				wait = time.Minute
			}
			return &RateLimitError{Limit: limit, Window: name, RetryAfter: wait}
		}
		return nil
	}
	if err := check(l.cfg.MaxGamesPerHour, time.Hour, "hour"); err != nil {
		return err
	}
	return check(l.cfg.MaxGamesPerDay, 24*time.Hour, "day")
}

// SetOnGame registers f to be called after each game has been written to the
// dataset (the UI uses it to offer the game for replay).
func (l *Live) SetOnGame(f func(dataset.GameRecord, []dataset.MoveRecord)) {
	l.mu.Lock()
	l.onGame = f
	l.mu.Unlock()
}

// Session returns a session by ID, or nil.
func (l *Live) Session(id string) *Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessions[id]
}

// Start begins a new game. A game still in progress is abandoned (and saved as
// such if the agent had played graded moves).
func (l *Live) Start(o StartOptions) (*Session, error) {
	l.startMu.Lock()
	defer l.startMu.Unlock()

	humanColor := chess.White
	switch o.HumanColor {
	case "", "white":
	case "black":
		humanColor = chess.Black
	default:
		return nil, fmt.Errorf("human_color must be white or black, not %q", o.HumanColor)
	}
	script := o.Script
	if script == nil {
		script = l.cfg.Script
	}
	modelID := o.Model
	if modelID == "" {
		modelID = l.cfg.DefaultModel
	}
	var model modelEntry
	vsEngine := modelID == StockfishModelID
	if vsEngine {
		if !l.cfg.StockfishOpponent {
			return nil, ErrNoEngineOpponent
		}
		model = l.stockfishEntry()
	} else {
		mi, ok := l.byID[modelID]
		if !ok {
			return nil, fmt.Errorf("%w %q", ErrUnknownModel, o.Model)
		}
		model = l.models[mi]
	}

	l.mu.Lock()
	prev := l.cur
	l.mu.Unlock()
	if prev != nil && l.cfg.Exclusive && !prev.Ended() {
		return nil, ErrGameInProgress
	}
	l.mu.Lock()
	var err error
	if !vsEngine { // Stockfish calls no model, so the spend limit never refuses it
		err = l.spendLimit()
	}
	if err == nil {
		err = l.rateLimit()
	}
	l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if prev != nil {
		if !prev.Ended() {
			prev.Abort()
		}
		select {
		case <-prev.done:
		case <-time.After(15 * time.Second):
			log.Printf("live: previous game %s is slow to finish; starting the next one anyway", prev.ID)
		}
	}
	if err := l.p.grader.NewGame(); err != nil {
		return nil, err
	}
	var opp Opponent
	if vsEngine {
		var err error
		if opp, err = l.newEngineOpponent(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEngineUnavailable, err)
		}
		if err := opp.NewGame(); err != nil {
			opp.Close()
			return nil, fmt.Errorf("%w: %v", ErrEngineUnavailable, err)
		}
	}

	l.mu.Lock()
	l.seq++
	seq := l.seq
	l.starts = append(l.starts, l.now())
	l.saveLimits()
	l.mu.Unlock()

	started := time.Now().UTC()
	s := &Session{
		ID:         newSessionID(started, seq),
		live:       l,
		humanColor: humanColor,
		human:      NewHumanOpponent(),
		model:      model,
		engine:     opp,
		player:     o.Player,
		script:     script,
		started:    started,
		done:       make(chan struct{}),
		changed:    make(chan struct{}),
	}
	s.agentColor = chess.Black
	if humanColor == chess.Black {
		s.agentColor = chess.White
	}
	if opp == nil { // a Stockfish game has no model, so no coach
		s.coach = l.newCoachState(model, l.cfg.Seed+int64(seq)*104729+1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	l.mu.Lock()
	l.sessions[s.ID] = s
	l.order = append(l.order, s.ID)
	for len(l.order) > keepSessions {
		delete(l.sessions, l.order[0])
		l.order = l.order[1:]
	}
	l.cur = s
	l.mu.Unlock()

	s.emit("game_started", map[string]any{
		"id": s.ID, "human_color": colorName(humanColor), "agent_color": colorName(s.agentColor),
		"model": model.Agent.Model, "model_id": model.ID, "model_label": model.Label,
		"provider": model.provider, "mock": model.provider == "mock", "player": o.Player,
		"opponent": s.opponentKind(), "engine": opp != nil,
		"start_fen":       chess.NewGame().Position().String(),
		"move_timeout_ms": s.moveTimeoutMS(),
		"idle_timeout_ms": l.cfg.IdleTimeout.Milliseconds(),
		"token_budget":    l.cfg.GameTokenBudget,
		"script":          script,
	})
	go s.run(ctx, seq)
	return s, nil
}

// Close abandons the current game and stops the engines.
func (l *Live) Close() {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	if cur != nil {
		cur.Abort()
		select {
		case <-cur.done:
		case <-time.After(15 * time.Second):
		}
	}
	l.p.close()
}

// Session is one human-vs-agent game.
type Session struct {
	ID         string
	live       *Live
	humanColor chess.Color
	agentColor chess.Color
	human      *HumanOpponent
	model      modelEntry
	engine     Opponent // Stockfish, when it plays instead of the AI agent; nil otherwise
	player     string
	script     []string
	started    time.Time
	cancel     context.CancelFunc
	done       chan struct{}

	mu       sync.Mutex
	events   []Event
	changed  chan struct{} // closed and replaced on every event
	finished bool
	ended    bool // the game itself is over (game_over emitted); grading and saving may still run

	coach *coachState // nil when the coach is off

	usageMu       sync.Mutex
	tokensUsed    int // the agent's model tokens: the only ones that end a game
	coachTokens   int // the coach's settled tokens, against its own allowance
	coachReserved int // worst-case tokens set aside for coach calls in flight
}

// opponentKind is "stockfish" when Stockfish plays the other side, else "ai".
func (s *Session) opponentKind() string {
	if s.engine != nil {
		return "stockfish"
	}
	return "ai"
}

// runMode is the gambit.run.mode of the session's traces. A game against the
// AI agent is "human", as it always was; one against Stockfish has its own
// value so the AI-only views (the deck's live slides among them) never
// include it.
func (s *Session) runMode() string {
	if s.engine != nil {
		return dataset.ModeHumanStockfish
	}
	return dataset.ModeHuman
}

// opponentAttr is the gambit.opponent value to record: "stockfish", or "" for
// an AI game, whose records stay as they were.
func (s *Session) opponentAttr() string {
	if s.engine != nil {
		return "stockfish"
	}
	return ""
}

// moveTimeoutMS is the cap the UI draws its clock against: the agent's move
// cap, or 0 (no clock) for Stockfish, which answers in a fraction of a second.
func (s *Session) moveTimeoutMS() int64 {
	if s.engine != nil {
		return 0
	}
	return s.live.cfg.MoveTimeout.Milliseconds()
}

// Player is the label of who started the game ("" on a laptop).
func (s *Session) Player() string { return s.player }

// Submit plays the human's move. It is rejected, and the game keeps waiting,
// if it is not the human's turn or the move is illegal.
func (s *Session) Submit(move string) (HumanMove, error) { return s.human.Submit(move) }

// Resign gives the game up.
func (s *Session) Resign() { s.human.Resign() }

// Abort abandons the game.
func (s *Session) Abort() {
	s.cancel()
	if s.coach != nil {
		s.coach.stop()
	}
}

// Ended reports whether the game is over. It may still be grading and saving.
func (s *Session) Ended() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ended
}

// Done is closed once the game has ended and been saved.
func (s *Session) Done() <-chan struct{} { return s.done }

// Events returns the events after the one with ID `after` (0 for all), a
// channel that closes when more arrive, and whether the log is complete.
func (s *Session) Events(after int) (evs []Event, more <-chan struct{}, complete bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if after < 0 {
		after = 0
	}
	if after < len(s.events) {
		evs = append(evs, s.events[after:]...)
	}
	return evs, s.changed, s.finished
}

func (s *Session) emit(typ string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte(`{}`)
	}
	s.mu.Lock()
	s.events = append(s.events, Event{ID: len(s.events) + 1, Type: typ, Data: b})
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *Session) finish() {
	s.mu.Lock()
	s.finished = true
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	close(s.done)
}

func (s *Session) notice(level, msg string) {
	s.emit("notice", map[string]any{"level": level, "message": msg})
}

// run plays the game: the human's turn waits for Submit, the agent's turn
// runs a traced decision.
func (s *Session) run(ctx context.Context, seq int) {
	defer s.finish()
	l := s.live
	p := l.p
	cfg := l.cfg

	seed := cfg.Seed + int64(seq)*104729
	// A Stockfish game has no model: no client, no agent. The engine is closed
	// with the game.
	var (
		ag       *agent.Agent
		provider = s.model.provider
	)
	if s.engine != nil {
		defer s.engine.Close()
	} else {
		var brain llm.Brain
		if p.brain != nil {
			brain = engineBrain{p.brain}
		}
		client := s.model.NewClient(seed, brain)
		ag = agent.New(s.model.Agent, client, seed)
		provider = client.Provider()
	}
	modelName := s.model.Agent.Model

	g := chess.NewGame()
	var (
		wg      sync.WaitGroup
		recMu   sync.Mutex
		records []dataset.MoveRecord
		failure error
	)
	scriptIdx, scriptOK := 0, len(s.script) > 0
	var idled, overBudget bool

	for g.Outcome() == chess.NoOutcome && len(g.Moves()) < cfg.MaxPlies {
		if ctx.Err() != nil {
			break
		}
		if s.human.Resigned() {
			g.Resign(s.humanColor)
			break
		}
		pos := g.Position()

		if pos.Turn() == s.agentColor {
			if used, _ := s.tokenCounts(); cfg.GameTokenBudget > 0 && used >= cfg.GameTokenBudget {
				overBudget = true
				s.notice("warn", fmt.Sprintf("This game used its %d-token budget, so it ends here.", cfg.GameTokenBudget))
				break
			}
			ply := len(g.Moves()) + 1
			opts := moveOpts{
				mode: s.runMode(), timeout: cfg.MoveTimeout, model: modelName, player: s.player, opponent: s.opponentAttr(),
				started: func(traceID string) {
					s.emit("agent_thinking", map[string]any{
						"ply": ply, "trace_id": traceID,
						"started_ms": time.Now().UnixMilli(), "timeout_ms": s.moveTimeoutMS(),
					})
				},
				decided: func(d decision) {
					st := d.Stats
					s.addTokens(st.InputTokens + st.OutputTokens)
					l.addSpend(s.model.Price, st.InputTokens, st.OutputTokens)
					ev := map[string]any{
						"ply": d.Ply, "move_number": d.MoveNumber, "color": d.Color,
						"san": d.SAN, "uci": d.UCI, "fen_after": d.FENAfter, "trace_id": d.TraceID,
						"explain":    d.Explain,
						"latency_ms": float64(d.Latency.Microseconds()) / 1000,
						"chat_calls": st.ChatCalls, "tool_calls": st.ToolCalls,
						"input_tokens": st.InputTokens, "output_tokens": st.OutputTokens,
						"reasoning_tokens": st.ReasoningTokens, "illegal_attempts": st.IllegalAttempts,
						"finish_length": st.FinishLength, "fallback": st.Fallback, "timed_out": st.TimedOut,
						"legal_move_count": d.LegalMoves, "reasoning": truncate(st.Reasoning, 4000),
						"opponent": s.opponentKind(),
					}
					// The move's real spans so far; see maxMoveSpans. Omitted when
					// no span processor is installed (OTEL_SDK_DISABLED).
					if spans := telemetry.Spans.Snapshot(d.TraceID, maxMoveSpans); len(spans) > 0 {
						ev["spans"] = spans
					}
					s.emit("agent_moved", ev)
				},
			}
			var (
				pm  *pendingMove
				err error
			)
			if s.engine != nil {
				pm, err = p.decideEngine(ctx, g, s.engine, s.ID, opts)
			} else {
				ag.OnProgress = func(st agent.Stats) {
					s.emit("agent_progress", map[string]any{
						"ply": ply, "chat_calls": st.ChatCalls, "tool_calls": st.ToolCalls,
						"input_tokens": st.InputTokens, "output_tokens": st.OutputTokens,
						"illegal_attempts": st.IllegalAttempts,
					})
				}
				pm, err = p.decide(ctx, g, ag, provider, s.ID, opts)
			}
			if err != nil {
				if ctx.Err() == nil {
					failure = fmt.Errorf("agent move: %w", err)
					if s.engine != nil {
						failure = fmt.Errorf("stockfish move: %w", err)
					}
				}
				break
			}
			s.rememberMove(pm.ply, pm.before, pm.mv, false)
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec, err := pm.finish()
				if err != nil {
					if ctx.Err() == nil {
						log.Printf("live %s: grading ply %d: %v", s.ID, pm.ply, err)
						s.notice("warn", fmt.Sprintf("Stockfish could not grade move %d (%v); it is left out of the dataset.", pm.ply, err))
					}
					return
				}
				if !cfg.KeepReasoning {
					rec.Reasoning = ""
				}
				recMu.Lock()
				records = append(records, rec)
				recMu.Unlock()
				s.rememberGrade(pm.ply, pm.grade)
				ev := map[string]any{
					"ply": rec.Ply, "class": rec.Class, "cp_loss": rec.CPLoss,
					"win_chance_drop": rec.WinChanceDrop, "best_move": rec.BestMove,
					"eval_before_cp": rec.EvalBeforeCP, "eval_after_cp": rec.EvalAfterCP,
					"win_pct_lost": WinPercentLost(pm.grade),
				}
				ev["eval_white_cp"], ev["eval_white_mate"] = WhiteEval(rec.Ply, rec.EvalAfterCP)
				if note, ok := Coach(pm.before, pm.mv, pm.grade, false); ok {
					ev["coach"] = note
				}
				s.emit("agent_graded", ev)
			}()
			continue
		}

		// The human's turn.
		var legal []string
		for _, m := range pos.ValidMoves() {
			legal = append(legal, chess.UCINotation{}.Encode(pos, m))
		}
		scripted, scriptedUCI := "", ""
		if scriptOK && scriptIdx < len(s.script) {
			if mv := agent.ParseMove(pos, s.script[scriptIdx]); mv != nil {
				scripted = chess.AlgebraicNotation{}.Encode(pos, mv)
				scriptedUCI = chess.UCINotation{}.Encode(pos, mv)
			} else {
				scriptOK = false
				s.notice("info", fmt.Sprintf("The scripted move %q is not legal in this position: play freely from here.", s.script[scriptIdx]))
			}
		}
		s.human.Expect(g) // accept a move before announcing the turn, not after
		s.emit("human_turn", map[string]any{
			"ply": len(g.Moves()) + 1, "fen": pos.String(), "legal": legal,
			"scripted": scripted, "scripted_uci": scriptedUCI,
		})
		hctx, hcancel := ctx, context.CancelFunc(func() {})
		if cfg.IdleTimeout > 0 {
			hctx, hcancel = context.WithTimeout(ctx, cfg.IdleTimeout)
		}
		mv, err := s.human.Move(hctx, g)
		hcancel()
		if errors.Is(err, ErrResigned) {
			g.Resign(s.humanColor)
			break
		}
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				idled = true
				s.notice("warn", fmt.Sprintf("No move for %s, so the game was ended.", cfg.IdleTimeout))
			}
			break // the game was abandoned or went idle
		}
		san := chess.AlgebraicNotation{}.Encode(pos, mv)
		uci := chess.UCINotation{}.Encode(pos, mv)
		if err := g.Move(mv); err != nil {
			failure = fmt.Errorf("apply %s: %w", san, err)
			break
		}
		if scriptOK {
			if scripted == "" || scripted != san {
				scriptOK = false // the presenter left the script
			}
			scriptIdx++
		}
		ply := len(g.Moves())
		s.emit("human_moved", map[string]any{
			"ply": ply, "san": san, "uci": uci, "fen_after": g.Position().String(),
			"explain": Describe(pos, mv),
		})
		s.rememberMove(ply, pos, mv, true)
		// Grade the move in the background: the board and the agent's turn do
		// not wait for Stockfish, and a failure only hides the grade.
		wg.Add(1)
		go func(before *chess.Position, mv *chess.Move, after *chess.Game, ply int, san, uci string) {
			defer wg.Done()
			s.gradeHuman(ctx, before, mv, after, ply, san, uci)
		}(pos, mv, g.Clone(), ply, san, uci)
	}

	// --- the end ---
	method := g.Method().String()
	switch {
	case failure != nil:
		method = "Error"
		log.Printf("live %s: %v", s.ID, failure)
		s.emit("error", map[string]any{"message": failure.Error()})
	case idled:
		method = "IdleTimeout"
	case overBudget:
		method = "TokenBudget"
	case ctx.Err() != nil:
		method = "Abandoned"
	case g.Outcome() == chess.NoOutcome:
		method = "MaxPlies"
	}
	s.emit("game_over", map[string]any{
		"result": g.Outcome().String(), "method": method, "plies": len(g.Moves()),
	})
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()

	waited := make(chan struct{})
	go func() { wg.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(20 * time.Second):
		s.notice("warn", "Grading is taking too long; saving the game with the moves graded so far.")
	}

	recMu.Lock()
	moves := append([]dataset.MoveRecord(nil), records...)
	recMu.Unlock()
	sort.Slice(moves, func(a, b int) bool { return moves[a].Ply < moves[b].Ply })

	res := dataset.GameRecord{
		GameID: s.ID, Provider: provider, Model: modelName, Player: s.player,
		AgentColor: colorName(s.agentColor),
		Result:     g.Outcome().String(), Method: method, Plies: len(g.Moves()),
		PGN: g.String(), StartedAt: s.started.Format(time.RFC3339),
		Mode: dataset.ModeHuman,
	}
	res.Blunders, res.Mistakes = tally(moves)
	saved := false
	// A Stockfish game is left out of the dataset: its moves are not a model's,
	// and the analysis must never count them.
	if cfg.Writer != nil && len(moves) > 0 && s.engine == nil {
		if err := cfg.Writer.WriteGame(res, moves); err != nil {
			log.Printf("live %s: saving game: %v", s.ID, err)
			s.notice("warn", "Could not save the game to the dataset: "+err.Error())
		} else {
			saved = true
			l.mu.Lock()
			onGame := l.onGame
			l.mu.Unlock()
			if onGame != nil {
				onGame(res, moves)
			}
		}
	}
	log.Printf("live game %s: agent=%s result=%s (%s) plies=%d blunders=%d mistakes=%d saved=%t",
		s.ID, res.AgentColor, res.Result, res.Method, res.Plies, res.Blunders, res.Mistakes, saved)
	s.emit("game_saved", map[string]any{
		"game_id": s.ID, "saved": saved, "blunders": res.Blunders, "mistakes": res.Mistakes,
	})
}

// newSessionID returns "h<UTC timestamp>-<seq>-<64 random bits as hex>". The
// readable prefix is for humans; the random suffix makes the ID unguessable,
// since anyone holding it may act on the session.
func newSessionID(started time.Time, seq int) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return fmt.Sprintf("h%s-%04d-%s", started.Format("20060102T150405"), seq, hex.EncodeToString(b[:]))
}
