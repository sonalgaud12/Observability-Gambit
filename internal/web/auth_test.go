package web

import (
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sonalgaud12/observability-gambit/internal/dataset"
)

const (
	pubID   = "opus-g1"   // a curated agent-vs-engine game
	privID  = "g-private" // an agent-vs-engine game in the live data folder
	humanID = "h-nic"     // a game a person played, labelled with their passcode name
)

const tinyPGN = "\n1. e4 e5 2. Nf3 Nc6 *\n"

func writeGames(t *testing.T, dir string, gs ...dataset.GameRecord) {
	t.Helper()
	w, err := dataset.NewWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, g := range gs {
		g.PGN = tinyPGN
		if err := w.WriteGame(g, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// gatedServer runs the real handlers the way the shared deployment does:
// login required, a curated public folder, a live data folder that holds a
// human game, and human mode on with the mock model.
func gatedServer(t *testing.T) *liveServer {
	t.Helper()
	pub := t.TempDir()
	writeGames(t, pub,
		dataset.GameRecord{GameID: pubID, Model: "claude-opus-5-5", AgentColor: "white", Result: "1-0"},
		// a human game in the curated folder is refused, whatever put it there
		dataset.GameRecord{GameID: "h-in-public", Model: "m", Mode: dataset.ModeHuman, Player: "sonal"},
		dataset.GameRecord{GameID: "labelled", Model: "m", Player: "nic"},
	)
	return newLiveServerOpts(t, nil, func(o *Options) {
		writeGames(t, o.DataDir,
			dataset.GameRecord{GameID: privID, Model: "claude-haiku-5-5", AgentColor: "black", Result: "0-1"},
			dataset.GameRecord{GameID: humanID, Model: "mock", Mode: dataset.ModeHuman, Player: "nic"},
		)
		o.PublicDataDir = pub
		o.RequireLogin = true
	})
}

func do(t *testing.T, s *liveServer, method, path, asUser, body string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if asUser != "" {
		req.Header.Set(UserHeader, asUser)
	}
	resp, err := http.DefaultTransport.RoundTrip(req) // no redirects followed
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func gameIDs(t *testing.T, body string) []string {
	t.Helper()
	var gs []struct {
		ID string `json:"game_id"`
	}
	if err := json.Unmarshal([]byte(body), &gs); err != nil {
		t.Fatalf("games: %v: %s", err, body)
	}
	var ids []string
	for _, g := range gs {
		ids = append(ids, g.ID)
	}
	return ids
}

// An anonymous visitor reaches the public pages and the read-only data, and
// nothing else.
func TestAnonymousReachesOnlyThePublicPart(t *testing.T) {
	s := gatedServer(t)
	for _, p := range []string{
		"/", "/index.html", "/replay.html", "/tutorial.html", "/tutorial", "/results.html", "/login.html",
		"/og.css", "/og.js", "/tutorial-core.js", "/tutorial-text.js", "/pieces/wK.svg",
		"/healthz", "/api/config", "/api/games", "/api/game?id=" + pubID,
	} {
		if code, _, _ := do(t, s, "GET", p, "", ""); code != 200 && code != 301 && code != 302 {
			t.Errorf("anonymous GET %s: %d, want it public", p, code)
		}
	}
	// Everything else is private: the AI endpoints, the live page, and any
	// path nobody has decided about (default deny).
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/live/new"}, {"POST", "/api/live/move"}, {"POST", "/api/live/coach"}, {"POST", "/api/live/resign"},
		{"GET", "/api/live/events?id=x"}, {"GET", "/api/live/state?id=x"},
		{"GET", "/api/live/new"}, {"GET", "/api/live/coach"},
		{"GET", "/live.html"}, {"GET", "/live"}, {"GET", "/login"},
		{"GET", "/api/some-route-added-later"}, {"POST", "/api/games"}, {"DELETE", "/api/game?id=" + pubID},
		{"GET", "/games.jsonl"}, {"GET", "/../etc/passwd"}, {"GET", "/api/live/"},
	} {
		code, body, h := do(t, s, c.method, c.path, "", "{}")
		if code != 401 {
			t.Errorf("anonymous %s %s: %d, want 401 (%s)", c.method, c.path, code, body)
		}
		if code == 401 && h.Get("WWW-Authenticate") == "" {
			t.Errorf("anonymous %s %s: 401 without a login challenge", c.method, c.path)
		}
	}
}

// The live API refuses an anonymous request even without the global gate: each
// handler checks for itself.
func TestLiveHandlersCheckLoginThemselves(t *testing.T) {
	s := gatedServer(t)
	srv := s.live
	_ = srv
	for _, p := range []string{"/api/live/new", "/api/live/move", "/api/live/resign", "/api/live/coach"} {
		req := httptest.NewRequest("POST", p, strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		// Call the handler that the mux holds for p, bypassing the gate.
		srv2, _, _ := newServer(Options{Addr: "x", DataDir: s.dir, Live: s.live, RequireLogin: true})
		mux := http.NewServeMux()
		srv2.liveRoutes(mux)
		mux.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s without the gate: %d, want 401", p, rec.Code)
		}
	}
}

func TestAnonymousNeverSeesHumanGamesOrPlayerLabels(t *testing.T) {
	s := gatedServer(t)
	code, body, _ := do(t, s, "GET", "/api/games", "", "")
	if code != 200 {
		t.Fatalf("games: %d", code)
	}
	ids := gameIDs(t, body)
	if len(ids) != 1 || ids[0] != pubID {
		t.Errorf("anonymous game list = %v, want only [%s]", ids, pubID)
	}
	for _, bad := range []string{`"player"`, `"mode"`, "nic", "sonal", privID, humanID, "h-in-public", "labelled"} {
		if strings.Contains(body, bad) {
			t.Errorf("anonymous game list contains %q: %s", bad, body)
		}
	}
	for _, id := range []string{privID, humanID, "h-in-public", "labelled", "nope"} {
		if code, _, _ := do(t, s, "GET", "/api/game?id="+id, "", ""); code != 404 {
			t.Errorf("anonymous GET /api/game?id=%s: %d, want 404", id, code)
		}
	}
	if code, body, _ := do(t, s, "GET", "/api/game?id="+pubID, "", ""); code != 200 || strings.Contains(body, "player") {
		t.Errorf("public game: %d %s", code, body)
	}
	// A spoofed header on a public path is the proxy's job to strip; but a
	// label alone must not reveal the private list to a request the proxy let by.
	// (Caddy removes X-Gambit-User from requests it did not authenticate.)
}

func TestAnonymousConfigHidesLiveAndTraces(t *testing.T) {
	s := gatedServer(t)
	var cfg struct {
		TraceURL   string         `json:"trace_url"`
		Live       map[string]any `json:"live"`
		LiveLocked bool           `json:"live_locked"`
		Auth       struct {
			Required bool    `json:"required"`
			User     *string `json:"user"`
		} `json:"auth"`
	}
	_, body, _ := do(t, s, "GET", "/api/config", "", "")
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Live != nil || !cfg.LiveLocked || cfg.TraceURL != "" || !cfg.Auth.Required || cfg.Auth.User != nil {
		t.Errorf("anonymous config = %s", body)
	}
	cfg.TraceURL, cfg.LiveLocked = "", false
	cfg.Live = nil
	_, body, _ = do(t, s, "GET", "/api/config", "nic", "")
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Live == nil || cfg.LiveLocked || cfg.TraceURL == "" || cfg.Auth.User == nil || *cfg.Auth.User != "nic" {
		t.Errorf("logged-in config = %s", body)
	}
}

// A logged-in person keeps today's behaviour: the full list, human mode.
func TestLoggedInKeepsEverything(t *testing.T) {
	s := gatedServer(t)
	_, body, _ := do(t, s, "GET", "/api/games", "nic", "")
	got := map[string]bool{}
	for _, id := range gameIDs(t, body) {
		got[id] = true
	}
	for _, want := range []string{pubID, privID, humanID} {
		if !got[want] {
			t.Errorf("logged-in list is missing %s: %s", want, body)
		}
	}
	if got["h-in-public"] || got["labelled"] {
		t.Errorf("a human game from the public folder was loaded: %s", body)
	}
	if code, _, _ := do(t, s, "GET", "/api/game?id="+humanID, "nic", ""); code != 200 {
		t.Errorf("logged-in game: %d", code)
	}
	if code, body, _ := do(t, s, "POST", "/api/live/new", "nic", `{"human_color":"white"}`); code != 200 {
		t.Errorf("logged-in new game: %d %s", code, body)
	}
	if code, _, _ := do(t, s, "GET", "/live.html", "nic", ""); code != 200 {
		t.Errorf("logged-in live.html: %d", code)
	}
}

func TestLoginRedirectsOnlyWithinTheSite(t *testing.T) {
	s := gatedServer(t)
	for next, want := range map[string]string{
		"":                     "/",
		"/live.html":           "/live.html",
		"//evil.example":       "/",
		"https://evil.example": "/",
		"/\\evil.example":      "/",
	} {
		code, _, h := do(t, s, "GET", "/login?next="+next, "nic", "")
		if code != 302 || h.Get("Location") != want {
			t.Errorf("login next=%q: %d %q, want 302 %q", next, code, h.Get("Location"), want)
		}
	}
}

// Without RequireLogin (a laptop) nothing changes: no login, everything open.
func TestNoLoginRequiredOnALaptop(t *testing.T) {
	s := newLiveServer(t)
	for _, p := range []string{"/live.html", "/api/live/state?id=x"} {
		if code, _, _ := do(t, s, "GET", p, "", ""); code == 401 {
			t.Errorf("%s: 401 on a server with no login", p)
		}
	}
}

// Every embedded file is private unless it is on the allowlist, and every
// allowlist entry exists, so a typo cannot silently open or close a page.
func TestPublicAllowlist(t *testing.T) {
	var files []string
	_ = fs.WalkDir(static, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, "/"+strings.TrimPrefix(p, "static/"))
		}
		return nil
	})
	req := func(p string) *http.Request { return httptest.NewRequest("GET", p, nil) }
	var public []string
	for _, f := range files {
		if isPublic(req(f)) {
			public = append(public, f)
		}
	}
	for _, f := range public {
		if f == "/live.html" {
			t.Errorf("live.html must stay private")
		}
	}
	for p := range publicPaths {
		if strings.HasPrefix(p, "/api/") || p == "/" || p == "/tutorial" || p == "/healthz" || p == "/favicon.ico" || p == "/faro.js" {
			continue
		}
		found := false
		for _, f := range files {
			found = found || f == p
		}
		if !found {
			t.Errorf("public path %s has no embedded file", p)
		}
	}
	if isPublic(httptest.NewRequest("POST", "/", nil)) || isPublic(req("/pieces/../live.html")) {
		t.Errorf("only GET and HEAD on a clean path are public")
	}
	t.Logf("public files: %v", public)
}

func TestFaroScript(t *testing.T) {
	get := func(url string) string {
		dir := t.TempDir()
		for _, f := range []string{"games.jsonl", "moves.jsonl"} {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		_, h, err := newServer(Options{DataDir: dir, FaroURL: url})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/faro.js", nil))
		if rec.Code != 200 {
			t.Fatalf("status %d", rec.Code)
		}
		return rec.Body.String()
	}
	if off := get(""); strings.Contains(off, "initializeFaro") {
		t.Error("with no --faro-url the script must not start Faro")
	}
	on := get("https://collector.example/collect/abc")
	for _, want := range []string{"initializeFaro", `"https://collector.example/collect/abc"`, "delete item.meta.user"} {
		if !strings.Contains(on, want) {
			t.Errorf("faro.js lacks %q", want)
		}
	}
}
