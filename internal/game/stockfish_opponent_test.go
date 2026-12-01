package game

import (
	"context"
	"errors"
	"math/rand"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/notnil/chess"

	"github.com/sonalgaud12/observability-gambit/internal/agent"
	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/llm"
	"github.com/sonalgaud12/observability-gambit/internal/telemetry/telemetrytest"
)

// These tests install their own telemetry providers, so they live in a file
// that sorts after the ones that read the package-level span recorder.

// stockfishFixture is a live setup that offers Stockfish. The opponent is a
// seeded random player standing in for the engine (so the tests need no
// binary); modelCalls counts every Chat the AI side would make after setup.
type stockfishFixture struct {
	*liveFixture
	rec        *telemetrytest.Recorder
	modelCalls *atomic.Int64
	gotElo     *atomic.Int64
	gotMS      *atomic.Int64
}

type countingClient struct {
	llm.Client
	n *atomic.Int64
}

func (c countingClient) Chat(ctx context.Context, r llm.Request) (llm.Response, error) {
	c.n.Add(1)
	return c.Client.Chat(ctx, r)
}

func newStockfishLive(t *testing.T, mutate func(*LiveConfig)) *stockfishFixture {
	t.Helper()
	rec := telemetrytest.Install(t)
	sf := &stockfishFixture{rec: rec, modelCalls: &atomic.Int64{}, gotElo: &atomic.Int64{}, gotMS: &atomic.Int64{}}
	sf.liveFixture = newLive(t, func(c *LiveConfig) {
		inner := c.NewClient
		c.NewClient = func(seed int64, brain llm.Brain) llm.Client {
			return countingClient{inner(seed, brain), sf.modelCalls}
		}
		c.StockfishOpponent = true
		c.NewEngineOpponent = func(elo, ms int) (Opponent, error) {
			sf.gotElo.Store(int64(elo))
			sf.gotMS.Store(int64(ms))
			return &randomOpponent{rng: rand.New(rand.NewSource(3))}, nil
		}
		if mutate != nil {
			mutate(c)
		}
	})
	// NewLive builds one client per model to learn its provider; only calls
	// from here on count.
	sf.modelCalls.Store(0)
	return sf
}

func TestStockfishIsOfferedNextToTheModels(t *testing.T) {
	f := newStockfishLive(t, func(c *LiveConfig) { c.Models = twoModels() })
	info := f.live.Info()
	if len(info.Models) != 3 || info.DefaultModel != "haiku-5.5" {
		t.Fatalf("models = %+v, default %q", info.Models, info.DefaultModel)
	}
	sf := info.Models[2]
	if sf.ID != StockfishModelID || !sf.Engine || sf.Provider != "stockfish" || !strings.Contains(sf.Label, "1400") {
		t.Errorf("stockfish option = %+v", sf)
	}
	for _, m := range info.Models[:2] {
		if m.Engine {
			t.Errorf("AI model %s is marked as an engine", m.ID)
		}
	}
}

func TestStockfishIsNotOfferedUnlessConfigured(t *testing.T) {
	f := newLive(t, func(c *LiveConfig) { c.Models = twoModels() })
	if n := len(f.live.Info().Models); n != 2 {
		t.Errorf("models = %d, want just the two AI ones", n)
	}
	if _, err := f.live.Start(StartOptions{Model: StockfishModelID}); !errors.Is(err, ErrNoEngineOpponent) {
		t.Errorf("err = %v, want ErrNoEngineOpponent", err)
	}
}

func TestNewLiveReservesTheStockfishID(t *testing.T) {
	m := twoModels()
	m[0].ID = StockfishModelID
	dir := t.TempDir()
	w, _ := dataset.NewWriter(dir)
	defer w.Close()
	_, err := NewLive(LiveConfig{Config: Config{
		Agent: agent.Config{Model: "m"}, NewClient: m[1].NewClient, MockBrainSkill: -1, Grader: fakeGrader{}, Writer: w,
	}, Models: m})
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("err = %v, want the ID refused as reserved", err)
	}
}

// Strength is server config, clamped; a request cannot change it.
func TestStockfishStrengthIsServerConfig(t *testing.T) {
	for _, tc := range []struct{ elo, ms, wantElo, wantMS int }{
		{0, 0, 1400, 100},
		{1700, 250, 1700, 250},
		{100, 999999, 1320, 5000},
		{9000, -5, 3190, 100},
	} {
		f := newStockfishLive(t, func(c *LiveConfig) { c.OpponentElo, c.OpponentMoveMS = tc.elo, tc.ms })
		s, err := f.live.Start(StartOptions{Model: StockfishModelID})
		if err != nil {
			t.Fatal(err)
		}
		if f.gotElo.Load() != int64(tc.wantElo) || f.gotMS.Load() != int64(tc.wantMS) {
			t.Errorf("config %d/%d: engine started at %d Elo, %dms; want %d, %d", tc.elo, tc.ms, f.gotElo.Load(), f.gotMS.Load(), tc.wantElo, tc.wantMS)
		}
		started := waitFor(t, s, 0, "game_started", nil)
		if started.data["opponent"] != "stockfish" || started.data["engine"] != true || started.data["model"] != "stockfish-"+strconv.Itoa(tc.wantElo) {
			t.Errorf("game_started = %v", started.data)
		}
		s.Abort()
		<-s.Done()
	}
}

func firstLegal(d map[string]any) string { return d["legal"].([]any)[0].(string) }

// A Stockfish game: the engine answers, the move is traced and graded, and no
// model is called anywhere (no agent, no coach, no tokens).
func TestStockfishGameCallsNoModel(t *testing.T) {
	f := newStockfishLive(t, func(c *LiveConfig) { c.GameTokenBudget = 1 }) // a budget the AI would exhaust at once
	s, err := f.live.Start(StartOptions{Model: StockfishModelID, Player: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	turn := waitFor(t, s, 0, "human_turn", nil)
	if _, err := s.Submit("e2e4"); err != nil {
		t.Fatal(err)
	}
	moved := waitFor(t, s, turn.ID, "agent_moved", nil)
	graded := waitFor(t, s, moved.ID, "agent_graded", nil)

	// Play on: the token budget (1) must not end a game with no tokens in it.
	turn2 := waitFor(t, s, moved.ID, "human_turn", nil)
	if _, err := s.Submit(firstLegal(turn2.data)); err != nil {
		t.Fatal(err)
	}
	moved2 := waitFor(t, s, turn2.ID, "agent_moved", nil)
	waitFor(t, s, moved2.ID, "human_turn", nil)
	s.Resign()
	over := waitFor(t, s, moved2.ID, "game_over", nil)
	if over.data["method"] != "Resignation" {
		t.Errorf("game_over = %v, want a resignation (not TokenBudget)", over.data)
	}
	saved := waitFor(t, s, over.ID, "game_saved", nil)
	<-s.Done()

	if n := f.modelCalls.Load(); n != 0 {
		t.Errorf("a Stockfish game made %d model calls", n)
	}
	for _, e := range types(s) {
		if strings.HasPrefix(e, "coach_") || e == "agent_progress" {
			t.Errorf("unexpected %s event in a Stockfish game", e)
		}
	}
	for k, want := range map[string]float64{"input_tokens": 0, "output_tokens": 0, "chat_calls": 0, "tool_calls": 0} {
		if moved.data[k] != want {
			t.Errorf("agent_moved %s = %v, want %v", k, moved.data[k], want)
		}
	}
	if moved.data["opponent"] != "stockfish" || moved.data["san"] == "" || moved.data["trace_id"] == "" {
		t.Errorf("agent_moved = %v", moved.data)
	}
	if graded.data["class"] != ClassGood {
		t.Errorf("the engine's move was not graded: %v", graded.data)
	}
	if saved.data["saved"] != false {
		t.Errorf("game_saved = %v: a Stockfish game must stay out of the dataset", saved.data)
	}
	if games, _ := dataset.LoadGames(f.dir); len(games) != 0 {
		t.Errorf("dataset has %d games", len(games))
	}
	select {
	case g := <-f.saved:
		t.Errorf("OnGame was called for a Stockfish game: %+v", g)
	default:
	}

	// --- telemetry: a chess.move trace with an engine span, and nothing from gen_ai ---
	traceID := moved.data["trace_id"].(string)
	names := map[string]map[string]string{}
	for _, sp := range f.rec.Spans.Ended() {
		if sp.SpanContext().TraceID().String() != traceID {
			continue
		}
		m := map[string]string{}
		for _, kv := range sp.Attributes() {
			if strings.HasPrefix(string(kv.Key), "gen_ai.") {
				t.Errorf("span %q carries %s", sp.Name(), kv.Key)
			}
			m[string(kv.Key)] = kv.Value.Emit()
		}
		names[sp.Name()] = m
	}
	for _, n := range []string{"chess.move", "chess.engine_move", "chess.evaluate"} {
		if _, ok := names[n]; !ok {
			t.Errorf("trace has no %q span: %v", n, names)
		}
	}
	for n := range names {
		if strings.HasPrefix(n, "invoke_agent") || strings.HasPrefix(n, "chat") || strings.HasPrefix(n, "execute_tool") || n == "chess.validate_move" {
			t.Errorf("a Stockfish move has a model span %q", n)
		}
	}
	root := names["chess.move"]
	for k, v := range map[string]string{
		"gambit.opponent": "stockfish", "gambit.run.mode": "human-stockfish", "gambit.player.label": "ada",
		"chess.game.id": s.ID, "chess.ply": "2", "chess.color": "black", "chess.move.class": ClassGood,
		"chess.opponent.type": "human",
	} {
		if root[k] != v {
			t.Errorf("root %s = %q, want %q", k, root[k], v)
		}
	}
	for _, k := range []string{"chess.fen", "chess.move.san", "chess.move.uci", "chess.eval.cp_loss", "chess.eval.best_move"} {
		if _, ok := root[k]; !ok {
			t.Errorf("root lacks %s", k)
		}
	}
	if names["chess.engine_move"]["gambit.opponent"] != "stockfish" {
		t.Errorf("engine span = %v", names["chess.engine_move"])
	}

	// The chess.move log record of PR 22, with the opponent, and no gen_ai keys.
	var rec *telemetrytest.Event
	for _, e := range f.rec.Events("chess.move") {
		if e.TraceID.String() == traceID {
			e := e
			rec = &e
		}
	}
	if rec == nil {
		t.Fatal("no chess.move log record for the Stockfish move")
	}
	for k, want := range map[string]string{
		"gambit.opponent": "stockfish", "gambit.run.mode": "human-stockfish", "gambit.player.label": "ada",
		"chess.game.id": s.ID, "chess.move.class": ClassGood, "event.name": "chess.move",
	} {
		if got := rec.Attrs[k].AsString(); got != want {
			t.Errorf("log record %s = %q, want %q", k, got, want)
		}
	}
	for k := range rec.Attrs {
		if strings.HasPrefix(k, "gen_ai.") {
			t.Errorf("log record carries %s", k)
		}
	}
	// No gen_ai evaluation event either: that one belongs to an invoke_agent span.
	if n := len(f.rec.Events("gen_ai.evaluation.result")); n != 0 {
		t.Errorf("%d gen_ai.evaluation.result events for a Stockfish game", n)
	}

	// The human's graded move trace is marked too.
	found := false
	for _, a := range f.rec.SpanAttrs("chess.human_move") {
		if a["gambit.opponent"].AsString() == "stockfish" && a["gambit.run.mode"].AsString() == "human-stockfish" {
			found = true
		}
	}
	if !found {
		t.Error("chess.human_move spans are not marked gambit.opponent=stockfish")
	}
}

// The AI path is untouched: same run mode, no opponent attribute, model calls happen.
func TestAIGameRecordsAreUnchangedWhenStockfishIsOffered(t *testing.T) {
	f := newStockfishLive(t, nil)
	s, err := f.live.Start(StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	turn := waitFor(t, s, 0, "human_turn", nil)
	if _, err := s.Submit("e2e4"); err != nil {
		t.Fatal(err)
	}
	moved := waitFor(t, s, turn.ID, "agent_moved", nil)
	waitFor(t, s, moved.ID, "agent_graded", nil)
	s.Abort()
	<-s.Done()
	if moved.data["opponent"] != "ai" || moved.data["chat_calls"].(float64) < 1 || f.modelCalls.Load() == 0 {
		t.Errorf("the AI did not play: %v, %d model calls", moved.data, f.modelCalls.Load())
	}
	traceID := moved.data["trace_id"].(string)
	for _, sp := range f.rec.Spans.Ended() {
		if sp.SpanContext().TraceID().String() != traceID {
			continue
		}
		for _, kv := range sp.Attributes() {
			if kv.Key == "gambit.opponent" {
				t.Errorf("AI span %q has gambit.opponent", sp.Name())
			}
			if kv.Key == "gambit.run.mode" && kv.Value.AsString() != "human" {
				t.Errorf("AI span %q has run mode %q, want human", sp.Name(), kv.Value.AsString())
			}
		}
	}
	for _, e := range f.rec.Events("chess.move") {
		if _, ok := e.Attrs["gambit.opponent"]; ok {
			t.Error("AI chess.move log record has gambit.opponent")
		}
		if e.Attrs["gambit.run.mode"].AsString() != "human" {
			t.Errorf("AI chess.move log record run mode = %q", e.Attrs["gambit.run.mode"].AsString())
		}
	}
	// The AI game is saved as before.
	select {
	case <-f.saved:
	case <-time.After(5 * time.Second):
		t.Error("the AI game was not saved")
	}
}

// With the real engine, when one is installed: a limited Stockfish plays a legal reply.
func TestStockfishOpponentWithTheRealEngine(t *testing.T) {
	path, err := exec.LookPath("stockfish")
	if err != nil {
		t.Skip("stockfish is not installed")
	}
	f := newStockfishLive(t, func(c *LiveConfig) {
		c.NewEngineOpponent = nil
		c.StockfishPath = path
		c.OpponentMoveMS = 30
	})
	s, err := f.live.Start(StartOptions{Model: StockfishModelID})
	if err != nil {
		t.Fatal(err)
	}
	turn := waitFor(t, s, 0, "human_turn", nil)
	if _, err := s.Submit("e2e4"); err != nil {
		t.Fatal(err)
	}
	moved := waitFor(t, s, turn.ID, "agent_moved", nil)
	pos := chess.NewGame()
	if err := pos.MoveStr("e4"); err != nil {
		t.Fatal(err)
	}
	if mv := agent.ParseMove(pos.Position(), moved.data["uci"].(string)); mv == nil {
		t.Errorf("Stockfish's reply %v is not legal after 1.e4", moved.data["uci"])
	}
	if f.modelCalls.Load() != 0 {
		t.Errorf("model calls = %d", f.modelCalls.Load())
	}
	s.Abort()
	<-s.Done()
}
