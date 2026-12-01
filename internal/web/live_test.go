package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/notnil/chess"

	"github.com/sonalgaud12/observability-gambit/internal/agent"
	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/game"
	"github.com/sonalgaud12/observability-gambit/internal/llm"
)

// fakeGrader stands in for Stockfish so the test needs no engine installed.
type fakeGrader struct{}

func (fakeGrader) NewGame() error { return nil }
func (fakeGrader) Close()         {}
func (fakeGrader) Grade(context.Context, *chess.Position, *chess.Move, *chess.Game) (game.Grade, error) {
	return game.Grade{EvalBeforeCP: 15, EvalAfterCP: 5, CPLoss: 10, WinChanceDrop: 0.01, Class: game.ClassGood, BestMove: "Nf3", Depth: 1}, nil
}

type liveServer struct {
	*httptest.Server
	dir  string
	live *game.Live
}

// newLiveServer runs the real handlers with the mock model, no API key and no Stockfish.
func newLiveServer(t *testing.T) *liveServer { return newLiveServerWith(t, nil) }

// newLiveServerWith lets a test turn on the shared-deployment limits and the model choice.
func newLiveServerWith(t *testing.T, mutate func(*game.LiveConfig)) *liveServer {
	return newLiveServerOpts(t, mutate, nil)
}

// newLiveServerOpts also lets a test change the web options (the login gate, the public folder).
func newLiveServerOpts(t *testing.T, mutate func(*game.LiveConfig), mutateOpts func(*Options)) *liveServer {
	t.Helper()
	t.Setenv("GAMBIT_MOCK_LATENCY_SCALE", "0.001")
	dir := t.TempDir()
	w, err := dataset.NewWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	cfg := game.LiveConfig{
		Config: game.Config{
			Agent: agent.Config{Model: "mock-1", Temperature: -1, MaxTokens: 256, MaxRetries: 3, Tools: true},
			NewClient: func(seed int64, brain llm.Brain) llm.Client {
				m := llm.NewMock(seed)
				m.Brain = brain
				return llm.Instrument(m)
			},
			MockBrainSkill: -1, GraderDepth: 1, MaxPlies: 200, Seed: 3, Writer: w, KeepReasoning: true,
			Grader: fakeGrader{},
		},
		MoveTimeout: 5 * time.Second,
		Script:      []string{"e4", "Nf3"},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	live, err := game.NewLive(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.Close)
	opts := Options{Addr: "x", DataDir: dir, TraceURL: ExploreTraceURL("http://grafana"), Live: live, TraceDelay: 20 * time.Second}
	if mutateOpts != nil {
		mutateOpts(&opts)
	}
	_, h, err := newServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &liveServer{Server: srv, dir: dir, live: live}
}

func (s *liveServer) post(t *testing.T, path string, body any, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, s.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (s *liveServer) get(t *testing.T, path string, into any) int {
	t.Helper()
	resp, err := http.Get(s.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if into != nil {
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

type stateEvent struct {
	ID   int            `json:"id"`
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// waitEvent polls the event log until an event of typ (matching pred) appears.
func (s *liveServer) waitEvent(t *testing.T, id, typ string, pred func(map[string]any) bool) stateEvent {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var st struct {
			Events []stateEvent `json:"events"`
		}
		s.get(t, "/api/live/state?id="+id, &st)
		for _, e := range st.Events {
			if e.Type == typ && (pred == nil || pred(e.Data)) {
				return e
			}
		}
		if time.Now().After(deadline) {
			var got []string
			for _, e := range st.Events {
				got = append(got, e.Type)
			}
			t.Fatalf("timed out waiting for %s; events: %v", typ, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func atPly(ply int) func(map[string]any) bool {
	return func(d map[string]any) bool { return d["ply"] == float64(ply) }
}

// TestHumanGameOverHTTP plays a short game through the HTTP API with the mock
// model, the way the stage UI does, then replays it from the recorded data.
func TestHumanGameOverHTTP(t *testing.T) {
	s := newLiveServer(t)

	// The UI learns from /api/config that human mode is on.
	var cfg struct {
		TraceURL string `json:"trace_url"`
		Live     struct {
			Info struct {
				Model         string   `json:"model"`
				Mock          bool     `json:"mock"`
				MoveTimeoutMS int      `json:"move_timeout_ms"`
				Script        []string `json:"script"`
			} `json:"info"`
			TraceDelayMS int `json:"trace_delay_ms"`
		} `json:"live"`
	}
	s.get(t, "/api/config", &cfg)
	if !cfg.Live.Info.Mock || cfg.Live.Info.MoveTimeoutMS != 5000 || cfg.Live.TraceDelayMS != 20000 || len(cfg.Live.Info.Script) != 2 {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.TraceURL != ExploreTraceURL("http://grafana") {
		t.Errorf("trace_url = %q, want the Grafana Explore link", cfg.TraceURL)
	}

	code, out := s.post(t, "/api/live/new", map[string]any{"human_color": "white"}, nil)
	if code != 200 {
		t.Fatalf("new: %d %v", code, out)
	}
	id := out["id"].(string)

	start := s.waitEvent(t, id, "game_started", nil)
	if start.Data["human_color"] != "white" || start.Data["model"] != "mock-1" || start.Data["move_timeout_ms"] != float64(5000) {
		t.Errorf("game_started = %v", start.Data)
	}
	turn := s.waitEvent(t, id, "human_turn", atPly(1))
	if turn.Data["scripted"] != "e4" {
		t.Errorf("scripted = %v", turn.Data["scripted"])
	}

	// Illegal moves, and moves for the wrong game, are refused with a reason.
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e5"}, nil); code != 422 || out["error"] == nil {
		t.Errorf("illegal move: %d %v", code, out)
	}
	if code, _ := s.post(t, "/api/live/move", map[string]any{"id": "nope", "move": "e2e4"}, nil); code != 404 {
		t.Errorf("unknown game: %d", code)
	}
	if code, _ := s.post(t, "/api/live/move", "not an object", nil); code != 400 {
		t.Errorf("bad body: %d", code)
	}

	// The scripted move, through the normal path.
	code, out = s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e4"}, nil)
	if code != 200 || out["san"] != "e4" || out["uci"] != "e2e4" {
		t.Fatalf("move: %d %v", code, out)
	}
	if code, _ := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "d2d4"}, nil); code != 409 {
		t.Errorf("a second move before the agent replied: %d, want 409", code)
	}

	moved := s.waitEvent(t, id, "agent_moved", atPly(2))
	if moved.Data["trace_id"] == "" || moved.Data["chat_calls"].(float64) < 1 || moved.Data["fen_after"] == "" {
		t.Errorf("agent_moved = %v", moved.Data)
	}
	graded := s.waitEvent(t, id, "agent_graded", atPly(2))
	if graded.Data["class"] != game.ClassGood {
		t.Errorf("agent_graded = %v", graded.Data)
	}

	// Ply 3: the human plays a second move, the agent answers, then the human resigns.
	s.waitEvent(t, id, "human_turn", atPly(3))
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "Nf3"}, nil); code != 200 {
		t.Fatalf("move 2: %d %v", code, out)
	}
	s.waitEvent(t, id, "agent_moved", atPly(4))
	s.waitEvent(t, id, "human_turn", atPly(5))
	if code, _ := s.post(t, "/api/live/resign", map[string]any{"id": id}, nil); code != 200 {
		t.Fatalf("resign: %d", code)
	}
	over := s.waitEvent(t, id, "game_over", nil)
	if over.Data["result"] != "0-1" || over.Data["method"] != "Resignation" || over.Data["plies"] != float64(4) {
		t.Errorf("game_over = %v", over.Data)
	}
	saved := s.waitEvent(t, id, "game_saved", nil)
	if saved.Data["saved"] != true {
		t.Fatalf("game_saved = %v", saved.Data)
	}

	// The game is in the dataset, marked as human, with both agent moves graded.
	moves, err := dataset.LoadMoves(s.dir)
	if err != nil || len(moves) != 2 {
		t.Fatalf("moves: %v, %v", moves, err)
	}
	for _, m := range moves {
		if m.Mode != dataset.ModeHuman || m.GameID != id || m.Class != game.ClassGood || m.TraceID == "" {
			t.Errorf("move record = %+v", m)
		}
	}

	// ...and the replay UI can play it back straight away.
	var list []struct {
		GameID string `json:"game_id"`
		Mode   string `json:"mode"`
	}
	s.get(t, "/api/games", &list)
	if len(list) != 1 || list[0].GameID != id || list[0].Mode != "human" {
		t.Errorf("games = %+v", list)
	}
	var replay struct {
		Plies []struct {
			SAN     string `json:"san"`
			ByAgent bool   `json:"by_agent"`
		} `json:"plies"`
	}
	if code := s.get(t, "/api/game?id="+id, &replay); code != 200 || len(replay.Plies) != 4 {
		t.Fatalf("replay: %d %+v", code, replay)
	}
	if replay.Plies[0].SAN != "e4" || replay.Plies[0].ByAgent || !replay.Plies[1].ByAgent || !replay.Plies[3].ByAgent {
		t.Errorf("replay plies = %+v", replay.Plies)
	}
}

type sseEvent struct {
	id, typ string
	data    map[string]any
}

// readSSE reads a stream until the server closes it.
func readSSE(t *testing.T, req *http.Request) []sseEvent {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur.typ != "" {
				out = append(out, cur)
			}
			cur = sseEvent{}
		case strings.HasPrefix(line, "id: "):
			cur.id = line[4:]
		case strings.HasPrefix(line, "event: "):
			cur.typ = line[7:]
		case strings.HasPrefix(line, "data: "):
			_ = json.Unmarshal([]byte(line[6:]), &cur.data)
		}
	}
	return out
}

// TestEventStreamResumes: the stream is the same log the state endpoint
// shows, ids count up from 1, and a reconnect with Last-Event-ID gets exactly
// the events it missed.
func TestEventStreamResumes(t *testing.T) {
	s := newLiveServer(t)
	_, out := s.post(t, "/api/live/new", map[string]any{}, nil)
	id := out["id"].(string)
	s.waitEvent(t, id, "human_turn", atPly(1))
	s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e4"}, nil)
	s.waitEvent(t, id, "human_turn", atPly(3))
	s.post(t, "/api/live/resign", map[string]any{"id": id}, nil)
	s.waitEvent(t, id, "game_saved", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newReq := func(last string) *http.Request {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/live/events?id="+id, nil)
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		return req
	}
	all := readSSE(t, newReq(""))
	if len(all) < 8 || all[0].typ != "game_started" || all[len(all)-1].typ != "game_saved" {
		t.Fatalf("stream = %v", all)
	}
	for i, e := range all {
		if e.id != strconv.Itoa(i+1) {
			t.Fatalf("event %d has id %s", i+1, e.id)
		}
	}
	rest := readSSE(t, newReq("3"))
	if len(rest) != len(all)-3 || rest[0].id != "4" || rest[0].typ != all[3].typ {
		t.Errorf("resume from 3 gave %d events starting at %v, want %d starting at %s", len(rest), rest[0].id, len(all)-3, all[3].typ)
	}
	if none := readSSE(t, newReq(strconv.Itoa(len(all)))); len(none) != 0 {
		t.Errorf("resuming at the end gave %d events", len(none))
	}

	// Unknown game.
	resp, _ := http.Get(s.URL + "/api/live/events?id=nope")
	if resp.StatusCode != 404 {
		t.Errorf("unknown game: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestLiveAPIRefusesOtherOrigins: a page on another origin must not be able to
// start games (and spend model credits) on the stage laptop.
func TestLiveAPIRefusesOtherOrigins(t *testing.T) {
	s := newLiveServer(t)
	if code, _ := s.post(t, "/api/live/new", map[string]any{}, map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Errorf("cross-origin new: %d, want 403", code)
	}
	if code, _ := s.post(t, "/api/live/new", map[string]any{}, map[string]string{"Origin": s.URL}); code != 200 {
		t.Errorf("same-origin new: %d, want 200", code)
	}
	resp, err := http.Get(s.URL + "/api/live/new")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET new: %d, want 405", resp.StatusCode)
	}
	if code, _ := s.post(t, "/api/live/new", map[string]any{"human_color": "purple"}, nil); code != 400 {
		t.Errorf("bad colour: %d, want 400", code)
	}
}

// Without --live there are no live routes at all, and replay is unchanged.
func TestReplayOnlyServerHasNoLiveAPI(t *testing.T) {
	dir := t.TempDir()
	w, _ := dataset.NewWriter(dir)
	w.Close()
	_, h, err := newServer(Options{Addr: "x", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/api/live/new", "application/json", strings.NewReader("{}"))
	if resp.StatusCode != 404 {
		t.Errorf("live API without --live: %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	var cfg map[string]any
	resp, _ = http.Get(srv.URL + "/api/config")
	_ = json.NewDecoder(resp.Body).Decode(&cfg)
	resp.Body.Close()
	if cfg["live"] != nil {
		t.Errorf("config advertises human mode: %v", cfg["live"])
	}
}

// --- shared-deployment behaviour ---

func TestHealthz(t *testing.T) {
	s := newLiveServer(t)
	resp, err := http.Get(s.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != "ok" {
		t.Errorf("/healthz = %d %q", resp.StatusCode, body)
	}

	// A replay-only server answers too.
	dir := t.TempDir()
	w, _ := dataset.NewWriter(dir)
	w.Close()
	_, h, err := newServer(Options{Addr: "x", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, _ = http.Get(srv.URL + "/healthz")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("replay-only /healthz = %d", resp.StatusCode)
	}
}

func TestSecondGameGets409AndTheFirstSurvives(t *testing.T) {
	s := newLiveServerWith(t, func(c *game.LiveConfig) { c.Exclusive = true })
	code, out := s.post(t, "/api/live/new", map[string]any{}, nil)
	if code != 200 {
		t.Fatalf("first game: %d %v", code, out)
	}
	first := out["id"].(string)
	s.waitEvent(t, first, "human_turn", nil)

	code, out = s.post(t, "/api/live/new", map[string]any{}, nil)
	if code != http.StatusConflict {
		t.Fatalf("second game: %d %v, want 409", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "in progress") {
		t.Errorf("409 body = %v", out)
	}
	// The first game is untouched and still takes a move.
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": first, "move": "e2e4"}, nil); code != 200 {
		t.Errorf("move in the first game: %d %v", code, out)
	}
	s.waitEvent(t, first, "agent_moved", nil)
}

func TestRateLimitIs429WithRetryAfter(t *testing.T) {
	s := newLiveServerWith(t, func(c *game.LiveConfig) { c.MaxGamesPerHour = 1 })
	if code, out := s.post(t, "/api/live/new", map[string]any{}, nil); code != 200 {
		t.Fatalf("first: %d %v", code, out)
	}
	b, _ := json.Marshal(map[string]any{})
	resp, err := http.Post(s.URL+"/api/live/new", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second: %d, want 429", resp.StatusCode)
	}
	secs, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || secs < 3000 || secs > 3600 {
		t.Errorf("Retry-After %q, want the hourly window's remaining wait in seconds", resp.Header.Get("Retry-After"))
	}
}

func TestModelChoiceAndPlayerLabelOverHTTP(t *testing.T) {
	mk := func(id, label, model string) game.ModelChoice {
		return game.ModelChoice{
			ID: id, Label: label,
			Agent: agent.Config{Model: model, Temperature: -1, MaxTokens: 256, MaxRetries: 3, Tools: true},
			NewClient: func(seed int64, brain llm.Brain) llm.Client {
				m := llm.NewMock(seed)
				m.Brain = brain
				return llm.Instrument(m)
			},
		}
	}
	s := newLiveServerWith(t, func(c *game.LiveConfig) {
		c.Models = []game.ModelChoice{mk("haiku-5.5", "Claude Haiku 5.5", "mock-claude-haiku-5-5"), mk("luna-6", "GPT-6 Luna", "mock-gpt-6-luna")}
	})

	var cfg struct {
		Live struct {
			Info struct {
				DefaultModel string `json:"default_model"`
				Models       []struct {
					ID, Label, Model string
				} `json:"models"`
			} `json:"info"`
		} `json:"live"`
	}
	s.get(t, "/api/config", &cfg)
	if len(cfg.Live.Info.Models) != 2 || cfg.Live.Info.DefaultModel != "haiku-5.5" || cfg.Live.Info.Models[1].Label != "GPT-6 Luna" {
		t.Errorf("config models = %+v", cfg.Live.Info)
	}

	// The label comes from the proxy header and is cleaned; an unknown model is refused.
	if code, _ := s.post(t, "/api/live/new", map[string]any{"model": "gpt-4o"}, nil); code != 400 {
		t.Errorf("model outside the allow-list: %d, want 400", code)
	}
	code, out := s.post(t, "/api/live/new", map[string]any{"model": "luna-6"},
		map[string]string{UserHeader: "sonal <b>"})
	if code != 200 {
		t.Fatalf("new: %d %v", code, out)
	}
	start := s.waitEvent(t, out["id"].(string), "game_started", nil)
	if start.Data["model"] != "mock-gpt-6-luna" || start.Data["model_id"] != "luna-6" || start.Data["player"] != "sonalb" {
		t.Errorf("game_started = %v", start.Data)
	}
}

func TestPlayerLabelIsCleaned(t *testing.T) {
	for in, want := range map[string]string{
		"sonal": "sonal", "Nic_2.0-x@y": "Nic_2.0-x@y", "a b": "ab", "<script>": "script",
		"": "", "x\r\ny": "xy", strings.Repeat("a", 90): strings.Repeat("a", 40),
	} {
		if got := playerLabel(in); got != want {
			t.Errorf("playerLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// The coach comments on the human's move, and "Ask the coach why" works on the
// agent's, over HTTP, with the mock model.
func TestCoachOverHTTP(t *testing.T) {
	s := newLiveServer(t)
	_, j := s.post(t, "/api/live/new", map[string]any{}, nil)
	id := j["id"].(string)
	s.waitEvent(t, id, "human_turn", nil)
	if code, _ := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e4"}, nil); code != 200 {
		t.Fatalf("move: %d", code)
	}
	c := s.waitEvent(t, id, "coach_comment", nil)
	if c.Data["kind"] != "comment" || c.Data["ply"] != float64(1) || c.Data["text"] == "" {
		t.Errorf("coach_comment = %v", c.Data)
	}
	s.waitEvent(t, id, "agent_graded", atPly(2))

	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": id, "ply": 2}, nil); code != 200 {
		t.Fatalf("ask the coach why: %d", code)
	}
	why := s.waitEvent(t, id, "coach_comment", func(d map[string]any) bool { return d["kind"] == "why" })
	if why.Data["ply"] != float64(2) || why.Data["text"] == "" {
		t.Errorf("why = %v", why.Data)
	}

	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": id, "ply": 40}, nil); code != 404 {
		t.Errorf("unknown move: %d, want 404", code)
	}
	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": "nope", "ply": 1}, nil); code != 404 {
		t.Errorf("unknown game: %d, want 404", code)
	}
	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": id, "ply": 2}, map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Errorf("cross-origin: %d, want 403", code)
	}
	var cfg struct {
		Live struct {
			Info struct {
				Coach bool `json:"coach"`
			} `json:"info"`
		} `json:"live"`
	}
	s.get(t, "/api/config", &cfg)
	if !cfg.Live.Info.Coach {
		t.Errorf("/api/config does not say the coach is on: %+v", cfg)
	}
}

func TestCoachOffOverHTTP(t *testing.T) {
	s := newLiveServerWith(t, func(c *game.LiveConfig) { c.NoCoach = true })
	_, j := s.post(t, "/api/live/new", map[string]any{}, nil)
	id := j["id"].(string)
	s.waitEvent(t, id, "human_turn", nil)
	s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e4"}, nil)
	s.waitEvent(t, id, "human_graded", nil)
	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": id, "ply": 1}, nil); code != 404 {
		t.Errorf("coach off: %d, want 404", code)
	}
}

// pickFirst is a stand-in Stockfish: the first legal move.
type pickFirst struct{}

func (pickFirst) Kind() string   { return "stockfish" }
func (pickFirst) NewGame() error { return nil }
func (pickFirst) Close()         {}
func (pickFirst) Move(_ context.Context, g *chess.Game) (*chess.Move, error) {
	return g.Position().ValidMoves()[0], nil
}

// The Stockfish opponent is chosen like a model, over the same API, and the
// game it starts has no coach and writes nothing to the dataset.
func TestStockfishGameOverHTTP(t *testing.T) {
	s := newLiveServerWith(t, func(c *game.LiveConfig) {
		c.StockfishOpponent = true
		c.NewEngineOpponent = func(elo, ms int) (game.Opponent, error) { return pickFirst{}, nil }
	})
	var cfg struct {
		Live struct {
			Info struct {
				Models []struct {
					ID     string `json:"id"`
					Engine bool   `json:"engine"`
				} `json:"models"`
			} `json:"info"`
		} `json:"live"`
	}
	s.get(t, "/api/config", &cfg)
	if m := cfg.Live.Info.Models; len(m) != 2 || m[1].ID != "stockfish" || !m[1].Engine || m[0].Engine {
		t.Errorf("models = %+v, want the AI model then stockfish", m)
	}

	code, out := s.post(t, "/api/live/new", map[string]any{"human_color": "white", "model": "stockfish"}, nil)
	if code != 200 {
		t.Fatalf("new: %d %v", code, out)
	}
	id := out["id"].(string)
	s.waitEvent(t, id, "game_started", func(d map[string]any) bool { return d["opponent"] == "stockfish" })
	s.waitEvent(t, id, "human_turn", atPly(1))
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e4"}, nil); code != 200 {
		t.Fatalf("move: %d %v", code, out)
	}
	moved := s.waitEvent(t, id, "agent_moved", nil)
	if moved.Data["input_tokens"] != float64(0) || moved.Data["opponent"] != "stockfish" {
		t.Errorf("agent_moved = %v", moved.Data)
	}
	s.waitEvent(t, id, "agent_graded", nil)
	if code, _ := s.post(t, "/api/live/coach", map[string]any{"id": id, "ply": 1}, nil); code != 404 {
		t.Errorf("coach on a Stockfish game: %d, want 404", code)
	}
	s.post(t, "/api/live/resign", map[string]any{"id": id}, nil)
	s.waitEvent(t, id, "game_saved", func(d map[string]any) bool { return d["saved"] == false })
	if games, _ := dataset.LoadGames(s.dir); len(games) != 0 {
		t.Errorf("dataset has %d games", len(games))
	}

	// Not offered unless the server turns it on.
	plain := newLiveServer(t)
	if code, _ := plain.post(t, "/api/live/new", map[string]any{"model": "stockfish"}, nil); code != 400 {
		t.Errorf("stockfish on a server without it: %d, want 400", code)
	}
}
