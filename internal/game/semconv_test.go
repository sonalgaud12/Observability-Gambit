package game

import (
	"context"
	"strings"
	"testing"

	"github.com/notnil/chess"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/sonalgaud12/observability-gambit/internal/agent"
	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/llm"
	"github.com/sonalgaud12/observability-gambit/internal/telemetry/telemetrytest"
)

// oneMove always answers with the same move.
type oneMove struct{ san string }

func (oneMove) Provider() string { return "scripted" }
func (o oneMove) Chat(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{ID: "resp-1", Model: "m", FinishReason: "stop", InputTokens: 50, OutputTokens: 5,
		Message: llm.Message{Role: "assistant", Content: "MOVE: " + o.san}}, nil
}

func TestGradeIsAnEvaluationResultEvent(t *testing.T) {
	rec := telemetrytest.Install(t)
	p, err := newGradingPlayer(Config{Grader: fakeGrader{blunderSAN: "e4", bestSAN: "d4"}, MockBrainSkill: -1, GraderDepth: 12}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Tools on, so tool_calls is reported (as 0: the model calls none). An agent
	// without tools reports no tool_calls point at all; see TestMetricToolCalls.
	ag := agent.New(agent.Config{Model: "m", Tools: true}, llm.Instrument(oneMove{"e4"}), 1)
	pm, err := p.decide(context.Background(), chess.NewGame(), ag, "scripted", "g-test", moveOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.finish(); err != nil {
		t.Fatal(err)
	}

	ev := rec.Events("gen_ai.evaluation.result")
	if len(ev) != 2 {
		t.Fatalf("want two evaluation events, got %d", len(ev))
	}
	byName := map[string]int{}
	for i, x := range ev {
		byName[x.Attrs["gen_ai.evaluation.name"].AsString()] = i
	}
	qi, ok1 := byName[EvaluationName]
	ci, ok2 := byName[CentipawnEvaluationName]
	if !ok1 || !ok2 {
		t.Fatalf("evaluation names = %v", byName)
	}
	e, cp := ev[qi], ev[ci]
	if cp.TraceID != e.TraceID || cp.SpanID != e.SpanID {
		t.Errorf("centipawn event parented elsewhere: %s/%s vs %s/%s", cp.TraceID, cp.SpanID, e.TraceID, e.SpanID)
	}
	if v, ok := cp.Attrs["gen_ai.evaluation.score.value"]; !ok || v.AsFloat64() <= 0 {
		t.Errorf("centipawn score.value = %v", v)
	}
	if _, ok := cp.Attrs["gen_ai.evaluation.score.label"]; ok {
		t.Errorf("centipawn event has a score.label")
	}
	if cp.Attrs["gen_ai.response.id"].AsString() != "resp-1" || cp.Attrs["chess.ply"].AsInt64() != e.Attrs["chess.ply"].AsInt64() {
		t.Errorf("centipawn attrs = %v", cp.Attrs)
	}
	agentSpan, ok := rec.Span("invoke_agent " + agent.Name)
	if !ok {
		t.Fatal("no invoke_agent span")
	}
	if e.TraceID != agentSpan.TraceID() || e.SpanID != agentSpan.SpanID() {
		t.Errorf("evaluation not correlated with the invoke_agent span: %s/%s vs %s/%s",
			e.TraceID, e.SpanID, agentSpan.TraceID(), agentSpan.SpanID())
	}
	if e.Severity != log.SeverityInfo {
		t.Errorf("severity = %v", e.Severity)
	}
	if e.Attrs["gen_ai.evaluation.name"].AsString() != EvaluationName ||
		e.Attrs["gen_ai.evaluation.score.label"].AsString() != ClassBlunder ||
		e.Attrs["gen_ai.evaluation.score.value"].AsFloat64() != 0.5 ||
		e.Attrs["gen_ai.response.id"].AsString() != "resp-1" {
		t.Errorf("evaluation attrs = %v", e.Attrs)
	}
	if expl := e.Attrs["gen_ai.evaluation.explanation"].AsString(); !strings.Contains(expl, "best was d4") || !strings.Contains(expl, "depth 12") {
		t.Errorf("explanation = %q", expl)
	}
	if want := e.Attrs["gen_ai.evaluation.explanation"].AsString(); e.Body != want {
		t.Errorf("event body = %q, want the explanation %q", e.Body, want)
	}

	a := rec.SpanAttrs("invoke_agent " + agent.Name)[0]
	if a["gambit.agent.version"].AsString() != agent.Version || a["gen_ai.agent.description"].AsString() != agent.Description {
		t.Errorf("invoke_agent span lacks version/description: %v", a)
	}
	// Removed from the invoke_agent span in v0.1.0; the version is under gambit.*.
	if _, ok := a["gen_ai.agent.version"]; ok {
		t.Errorf("invoke_agent span still has gen_ai.agent.version")
	}
	if e.Attrs["gen_ai.conversation.id"].AsString() != "g-test" {
		t.Errorf("evaluation event lacks the conversation id: %v", e.Attrs)
	}
	if a["gen_ai.usage.input_tokens"].AsInt64() != 50 {
		t.Errorf("invoke_agent token total = %v", a["gen_ai.usage.input_tokens"].AsInterface())
	}

	for name, want := range map[string]int64{
		"gen_ai.invoke_agent.inference_calls": 1,
		"gen_ai.invoke_agent.tool_calls":      0,
	} {
		m, ok := rec.Metric(t, name)
		if !ok {
			t.Errorf("no %s", name)
			continue
		}
		dp := m.Data.(metricdata.Histogram[int64]).DataPoints
		if len(dp) != 1 || dp[0].Count != 1 || dp[0].Sum != want {
			t.Errorf("%s = %+v, want one value %d", name, dp, want)
		}
	}
	m, ok := rec.Metric(t, "gen_ai.invoke_agent.duration")
	if !ok {
		t.Fatal("no gen_ai.invoke_agent.duration")
	}
	dp := m.Data.(metricdata.Histogram[float64]).DataPoints
	if b := dp[0].Bounds; len(b) != 20 || b[19] != 86400 {
		t.Errorf("invoke_agent.duration buckets = %v", b)
	}
}

// A fallback move was random, not the model's: its evaluation must not point
// at a model response.
func TestFallbackEvaluationHasNoResponseID(t *testing.T) {
	rec := telemetrytest.Install(t)
	p, err := newGradingPlayer(Config{Grader: fakeGrader{}, MockBrainSkill: -1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(agent.Config{Model: "m", MaxRetries: 1}, llm.Instrument(oneMove{"Qh5"}), 1) // always illegal
	pm, err := p.decide(context.Background(), chess.NewGame(), ag, "scripted", "g-test", moveOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.finish(); err != nil {
		t.Fatal(err)
	}
	ev := rec.Events("gen_ai.evaluation.result")
	if len(ev) != 2 { // stockfish_move_quality and stockfish_centipawn_loss
		t.Fatalf("want two evaluation events, got %d", len(ev))
	}
	for _, e := range ev {
		if _, has := e.Attrs["gen_ai.response.id"]; has {
			t.Errorf("fallback evaluation carries a response id")
		}
		if !e.Attrs["chess.fallback"].AsBool() {
			t.Errorf("fallback evaluation not marked")
		}
	}
}

// A graded agent move in a human game writes exactly one small chess.move log
// record, in the root span's trace, so a watcher can find the move in Loki
// seconds before trace search can and then load the trace by its ID.
func TestHumanMoveEmitsOneMoveLogRecord(t *testing.T) {
	rec := telemetrytest.Install(t)
	p, err := newGradingPlayer(Config{Grader: fakeGrader{blunderSAN: "e4", bestSAN: "d4"}, MockBrainSkill: -1, GraderDepth: 12}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(agent.Config{Model: "m", Tools: true}, llm.Instrument(oneMove{"e4"}), 1)
	pm, err := p.decide(context.Background(), chess.NewGame(), ag, "scripted", "g-test",
		moveOpts{mode: dataset.ModeHuman, player: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.finish(); err != nil {
		t.Fatal(err)
	}

	evs := rec.Events("chess.move")
	if len(evs) != 1 {
		t.Fatalf("want one chess.move log record, got %d", len(evs))
	}
	e := evs[0]
	root, ok := rec.Span("chess.move")
	if !ok {
		t.Fatal("no chess.move root span")
	}
	if e.TraceID != root.TraceID() || e.SpanID != root.SpanID() {
		t.Errorf("record not in the chess.move trace: %s/%s vs %s/%s", e.TraceID, e.SpanID, root.TraceID(), root.SpanID())
	}
	if e.Severity != log.SeverityInfo {
		t.Errorf("severity = %v", e.Severity)
	}
	for k, want := range map[string]string{
		"gambit.player.label": "ada", "gambit.run.mode": dataset.ModeHuman, "chess.game.id": "g-test",
		"chess.move.san": "e4", "chess.move.class": ClassBlunder, "event.name": "chess.move",
	} {
		if got := e.Attrs[k].AsString(); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := e.Attrs["chess.ply"].AsInt64(); got != 1 {
		t.Errorf("chess.ply = %d, want 1", got)
	}
	if _, ok := e.Attrs["chess.move.latency_ms"]; !ok {
		t.Error("record lacks chess.move.latency_ms")
	}
	// Small and not personal: only the contract's keys (plus the conversation id).
	for k := range e.Attrs {
		switch k {
		case "gambit.player.label", "gambit.run.mode", "chess.game.id", "chess.ply", "chess.move.san",
			"chess.move.class", "chess.move.latency_ms", "event.name", "gen_ai.conversation.id":
		default:
			t.Errorf("unexpected attribute %q on the chess.move record", k)
		}
	}
}

// Batch (non-human) games do not write the record.
func TestBatchMoveEmitsNoMoveLogRecord(t *testing.T) {
	rec := telemetrytest.Install(t)
	p, err := newGradingPlayer(Config{Grader: fakeGrader{}, MockBrainSkill: -1, GraderDepth: 12}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(agent.Config{Model: "m", Tools: true}, llm.Instrument(oneMove{"e4"}), 1)
	pm, err := p.decide(context.Background(), chess.NewGame(), ag, "scripted", "g-test", moveOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.finish(); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.Events("chess.move")); n != 0 {
		t.Errorf("batch move wrote %d chess.move records", n)
	}
}
