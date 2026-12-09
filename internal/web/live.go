package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/sonalgaud12/observability-gambit/internal/game"
)

// Human-mode API. A game is a session; the UI follows its event log.
//
//	POST /api/live/new      {human_color?, script?, model?}  start a game ("model":"stockfish" plays Stockfish instead of an AI model, when the server offers it) (409 if the server is exclusive and one is running; 429 over the game limits or the daily spend limit)
//	POST /api/live/move     {id, move}               play the human's move (UCI "e2e4"/"e7e8q" or SAN)
//	POST /api/live/resign   {id}
//	POST /api/live/coach    {id, ply}                "Ask the coach why" on any move; the answer is a coach_comment event (404 off/unknown move, 409 not graded yet or budget used, 429 busy)
//	GET  /api/live/events   ?id=                     server-sent events; resumes from Last-Event-ID
//	GET  /api/live/state    ?id=                     the whole event log as JSON
//
// With the login gate on, move, resign and coach answer 403 to anyone but the
// player who started the game (the same passcode label, or "public").
func (s *server) liveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/live/new", s.private(s.post(s.liveNew)))
	mux.HandleFunc("/api/live/move", s.private(s.post(s.liveMove)))
	mux.HandleFunc("/api/live/resign", s.private(s.post(s.liveResign)))
	mux.HandleFunc("/api/live/coach", s.private(s.post(s.liveCoach)))
	mux.HandleFunc("/api/live/events", s.private(s.liveEvents))
	mux.HandleFunc("/api/live/state", s.private(s.liveState))
	mux.HandleFunc("/live", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "live.html", http.StatusFound)
	})
}

// UserHeader is the request header a front proxy (Caddy) sets to the name of
// the passcode that authenticated the request. Its value labels the games a
// person plays; it is not a secret and the passcode never appears in it.
const UserHeader = "X-Gambit-User"

// playerLabel cleans a proxy-supplied label: letters, digits and . _ - @ only,
// at most 40 characters. Anything else is dropped, so a label can never carry
// markup or inject into a log line.
func playerLabel(v string) string {
	out := make([]rune, 0, len(v))
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-', r == '@':
			out = append(out, r)
		}
		if len(out) == 40 {
			break
		}
	}
	return string(out)
}

type apiError struct {
	Error string `json:"error"`
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(apiError{msg})
}

// post wraps a handler: POST only, JSON bodies only, and same-origin only. The
// API starts games that spend model credits, so a page on another origin must
// not be able to drive it just because the stage laptop is listening on
// localhost.
func (s *server) post(h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				fail(w, http.StatusForbidden, "cross-origin request refused")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		h(w, r)
	}
}

func (s *server) liveNew(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HumanColor string   `json:"human_color"`
		Script     []string `json:"script"`
		Model      string   `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	sess, err := s.opts.Live.Start(game.StartOptions{
		HumanColor: req.HumanColor, Script: req.Script, Model: req.Model, Player: s.playerFor(r),
	})
	switch {
	case errors.Is(err, game.ErrGameInProgress):
		fail(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, game.ErrRateLimited):
		secs := 60
		var rl *game.RateLimitError
		if errors.As(err, &rl) {
			secs = int(math.Ceil(rl.RetryAfter.Seconds()))
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		fail(w, http.StatusTooManyRequests, err.Error())
		return
	case errors.Is(err, game.ErrSpendLimit):
		secs := 3600
		var sl *game.SpendLimitError
		if errors.As(err, &sl) {
			secs = int(math.Ceil(sl.RetryAfter.Seconds()))
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		fail(w, http.StatusTooManyRequests, err.Error())
		return
	case errors.Is(err, game.ErrEngineUnavailable):
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	case err != nil:
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": sess.ID})
}

func (s *server) liveMove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Move string `json:"move"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	sess := s.ownSession(w, r, req.ID)
	if sess == nil {
		return
	}
	played, err := sess.Submit(req.Move)
	switch {
	case errors.Is(err, game.ErrNotYourTurn):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, game.ErrIllegalMove):
		fail(w, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		fail(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, map[string]any{"ok": true, "san": played.SAN, "uci": played.UCI})
	}
}

func (s *server) liveCoach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID  string `json:"id"`
		Ply int    `json:"ply"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	sess := s.ownSession(w, r, req.ID)
	if sess == nil {
		return
	}
	switch err := sess.AskCoach(req.Ply); {
	case errors.Is(err, game.ErrCoachOff), errors.Is(err, game.ErrUnknownPly):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, game.ErrNotGraded), errors.Is(err, game.ErrCoachBudget):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, game.ErrCoachBusy):
		w.Header().Set("Retry-After", "3")
		fail(w, http.StatusTooManyRequests, err.Error())
	case err != nil:
		fail(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, map[string]any{"ok": true})
	}
}

func (s *server) liveResign(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	sess := s.ownSession(w, r, req.ID)
	if sess == nil {
		return
	}
	sess.Resign()
	writeJSON(w, map[string]any{"ok": true})
}

// ownSession is the game a move, resignation or coach request is for, if this
// request may play in it; otherwise it answers 404 or 403 and returns nil.
func (s *server) ownSession(w http.ResponseWriter, r *http.Request, id string) *game.Session {
	sess := s.opts.Live.Session(id)
	if sess == nil {
		fail(w, http.StatusNotFound, "unknown game")
		return nil
	}
	if !s.mayPlayAs(r, sess.Player()) {
		fail(w, http.StatusForbidden, "this game was started by another player: you can watch it, not play in it")
		return nil
	}
	return sess
}

func (s *server) liveState(w http.ResponseWriter, r *http.Request) {
	sess := s.opts.Live.Session(r.URL.Query().Get("id"))
	if sess == nil {
		fail(w, http.StatusNotFound, "unknown game")
		return
	}
	evs, _, complete := sess.Events(0)
	writeJSON(w, map[string]any{"id": sess.ID, "complete": complete, "events": evs})
}

// liveEvents streams a session's event log as server-sent events. Every event
// carries its log position as the SSE id, so a browser that drops the
// connection (Wi-Fi, a laptop lid) reconnects with Last-Event-ID and replays
// exactly what it missed: the board cannot silently fall out of step.
func (s *server) liveEvents(w http.ResponseWriter, r *http.Request) {
	sess := s.opts.Live.Session(r.URL.Query().Get("id"))
	if sess == nil {
		fail(w, http.StatusNotFound, "unknown game")
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	after := 0
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.Atoi(v)
	} else if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.Atoi(v)
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 1000\n\n")
	fl.Flush()

	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		evs, more, complete := sess.Events(after)
		for _, ev := range evs {
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, ev.Data)
			after = ev.ID
		}
		fl.Flush()
		if complete && len(evs) == 0 {
			return
		}
		if len(evs) > 0 {
			continue // re-read: more may have arrived while writing
		}
		select {
		case <-more:
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}
