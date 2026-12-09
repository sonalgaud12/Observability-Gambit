package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/sonalgaud12/observability-gambit/internal/dataset"
	"github.com/sonalgaud12/observability-gambit/internal/game"
)

// publicPlayServer is the shared deployment with public play on: the login
// gate, the curated folder, a human game in the live folder, and human mode.
func publicPlayServer(t *testing.T, mutate func(*game.LiveConfig)) *liveServer {
	t.Helper()
	pub := t.TempDir()
	writeGames(t, pub, dataset.GameRecord{GameID: pubID, Model: "claude-opus-5-5", AgentColor: "white", Result: "1-0"})
	return newLiveServerOpts(t, mutate, func(o *Options) {
		writeGames(t, o.DataDir, dataset.GameRecord{GameID: humanID, Model: "mock", Mode: dataset.ModeHuman, Player: "nic"})
		o.PublicDataDir = pub
		o.RequireLogin = true
		o.PublicPlay = true
	})
}

// With public play on, anyone reaches the game page and its API, and the
// game is labelled "public"; nothing else the login locks is opened.
func TestPublicPlayOpensOnlyHumanMode(t *testing.T) {
	s := publicPlayServer(t, nil)
	for _, p := range []string{"/live.html", "/api/live/state?id=nope"} {
		if code, body, _ := do(t, s, "GET", p, "", ""); code == 401 {
			t.Errorf("anonymous GET %s: 401 with public play on (%s)", p, body)
		}
	}
	// Still locked: the login itself (so a passcode can still be given), and
	// any path nobody has listed.
	for _, c := range []struct{ method, path string }{
		{"GET", "/login"}, {"GET", "/api/some-route-added-later"}, {"POST", "/api/games"}, {"GET", "/games.jsonl"},
	} {
		if code, _, _ := do(t, s, c.method, c.path, "", "{}"); code != 401 {
			t.Errorf("anonymous %s %s: %d, want 401", c.method, c.path, code)
		}
	}
	// The game list stays the curated one; no trace links (Grafana is behind the passcode).
	_, body, _ := do(t, s, "GET", "/api/games", "", "")
	if ids := gameIDs(t, body); len(ids) != 1 || ids[0] != pubID {
		t.Errorf("anonymous game list = %v, want only the curated game", ids)
	}
	var cfg struct {
		TraceURL string `json:"trace_url"`
		Live     *struct {
			Info game.LiveInfo `json:"info"`
		} `json:"live"`
		LiveLocked bool `json:"live_locked"`
		Auth       struct {
			PublicPlay bool `json:"public_play"`
			User       any  `json:"user"`
		} `json:"auth"`
	}
	_, body, _ = do(t, s, "GET", "/api/config", "", "")
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Live == nil || cfg.LiveLocked || !cfg.Auth.PublicPlay || cfg.Auth.User != nil || cfg.TraceURL != "" {
		t.Errorf("anonymous config with public play = %s", body)
	}

	code, out := s.post(t, "/api/live/new", map[string]any{}, nil)
	if code != 200 {
		t.Fatalf("anonymous new game: %d %v", code, out)
	}
	start := s.waitEvent(t, out["id"].(string), "game_started", nil)
	if start.Data["player"] != PublicPlayer {
		t.Errorf("an anonymous game is labelled %v, want %q", start.Data["player"], PublicPlayer)
	}
}

// A passcode keeps its own label with public play on, and a public player
// cannot play in a game someone started with their passcode.
func TestPublicPlayKeepsPasscodeLabels(t *testing.T) {
	s := publicPlayServer(t, nil)
	code, out := s.post(t, "/api/live/new", map[string]any{}, map[string]string{UserHeader: "oss"})
	if code != 200 {
		t.Fatalf("passcode new game: %d %v", code, out)
	}
	id := out["id"].(string)
	start := s.waitEvent(t, id, "game_started", nil)
	if start.Data["player"] != "oss" {
		t.Errorf("a passcode game is labelled %v, want oss", start.Data["player"])
	}
	s.waitEvent(t, id, "human_turn", nil)
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"/api/live/move", map[string]any{"id": id, "move": "e2e4"}},
		{"/api/live/coach", map[string]any{"id": id, "ply": 1}},
		{"/api/live/resign", map[string]any{"id": id}},
	} {
		if code, out := s.post(t, c.path, c.body, nil); code != http.StatusForbidden {
			t.Errorf("public player on %s in oss's game: %d %v, want 403", c.path, code, out)
		}
		if code, out := s.post(t, c.path, c.body, map[string]string{UserHeader: "nic"}); code != http.StatusForbidden {
			t.Errorf("another passcode on %s in oss's game: %d %v, want 403", c.path, code, out)
		}
	}
	// Watching is still open to anyone with the ID.
	if code, _, _ := do(t, s, "GET", "/api/live/state?id="+id, "", ""); code != 200 {
		t.Errorf("watching oss's game: %d", code)
	}
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e4"}, map[string]string{UserHeader: "oss"}); code != 200 {
		t.Errorf("oss's own move: %d %v", code, out)
	}
}

// Without public play the gate is as before: human mode needs a passcode.
func TestPublicPlayOffByDefault(t *testing.T) {
	s := gatedServer(t)
	if code, _, _ := do(t, s, "GET", "/live.html", "", ""); code != 401 {
		t.Errorf("anonymous /live.html without public play: %d, want 401", code)
	}
	var cfg map[string]any
	_, body, _ := do(t, s, "GET", "/api/config", "", "")
	_ = json.Unmarshal([]byte(body), &cfg)
	if cfg["live"] != nil || cfg["live_locked"] != true {
		t.Errorf("config without public play = %s", body)
	}
}

// The daily spend limit answers 429 with a Retry-After until 00:00 UTC and a
// message that says so.
func TestSpendLimitIs429WithRetryAfter(t *testing.T) {
	s := publicPlayServer(t, func(c *game.LiveConfig) {
		c.MaxSpendPerDayUSD = 0.000001
		c.NoCoach = true
		c.Models = []game.ModelChoice{{
			ID: "m", Label: "M", Agent: c.Agent, NewClient: c.NewClient,
			Price: game.Price{InputPerMTok: 1e6, OutputPerMTok: 1e6},
		}}
	})
	code, out := s.post(t, "/api/live/new", map[string]any{"script": []string{}}, nil)
	if code != 200 {
		t.Fatalf("first: %d %v", code, out)
	}
	id := out["id"].(string)
	s.waitEvent(t, id, "human_turn", nil)
	if code, out := s.post(t, "/api/live/move", map[string]any{"id": id, "move": "e2e4"}, nil); code != 200 {
		t.Fatalf("move: %d %v", code, out)
	}
	s.waitEvent(t, id, "agent_moved", nil)
	s.post(t, "/api/live/resign", map[string]any{"id": id}, nil)
	s.waitEvent(t, id, "game_saved", nil)

	req, _ := http.NewRequest(http.MethodPost, s.URL+"/api/live/new", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e apiError
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over the spend limit: %d %q, want 429", resp.StatusCode, e.Error)
	}
	secs, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || secs < 60 || secs > 24*3600 {
		t.Errorf("Retry-After %q, want the seconds until 00:00 UTC", resp.Header.Get("Retry-After"))
	}
	if e.Error == "" || !strings.Contains(e.Error, "AI budget") || !strings.Contains(e.Error, "00:00 UTC") {
		t.Errorf("the message does not explain the limit: %q", e.Error)
	}
}
