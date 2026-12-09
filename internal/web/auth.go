package web

import (
	"net/http"
	"strings"

	"github.com/sonalgaud12/observability-gambit/internal/dataset"
)

// Access control.
//
// The site has a public part (the landing page, the tutorial, recorded games,
// the results) and a private part (everything that can call a model provider:
// human mode, the coach). The private part is the default: a request is public
// only if its path is in the allowlist below, so a route added later is locked
// until someone decides otherwise.
//
// The proxy (Caddy) does the first check: it asks for the passcode on every
// path that is not allowlisted, and on the allowlisted paths that depend on who
// is asking (the game list) it checks the passcode when one is sent. It then
// sets X-Gambit-User to the name of the passcode that was accepted, and removes
// that header from every other request. This server does the second check: with
// RequireLogin on, it refuses every non-public request that does not carry the
// header, and it never shows an anonymous request a game that is not in the
// public set. Run it with RequireLogin only behind a proxy that does this (the
// game's port must not be reachable except through the proxy).
//
// PublicPlay opens human mode (playPaths) to everyone: a request without the
// header may play, and its games are labelled PublicPlayer. It opens nothing
// else: an anonymous visitor still sees only the curated games, never the
// trace links, and the proxy still asks for the passcode on /login, so a
// person with a passcode keeps their own label.

// publicPaths are the only paths an anonymous visitor may GET. Keep this list
// in step with the @public matcher in deploy/gcp/Caddyfile: the e2e test
// (deploy/gcp/e2e.py) and TestPublicAllowlist check both.
var publicPaths = map[string]bool{
	"/":                 true,
	"/index.html":       true,
	"/replay.html":      true,
	"/tutorial.html":    true,
	"/tutorial":         true,
	"/results.html":     true,
	"/login.html":       true,
	"/og.css":           true,
	"/og.js":            true,
	"/tutorial-core.js": true,
	"/tutorial-text.js": true,
	"/faro.js":          true,
	"/favicon.ico":      true,
	"/healthz":          true,
	// The read-only data. Which games they list depends on who is asking.
	"/api/config": true,
	"/api/games":  true,
	"/api/game":   true,
}

// PublicPlayer is the player label of a game started without a passcode when
// PublicPlay is on. rotate-passcode.sh refuses it as a passcode name, so it
// always means "anyone".
const PublicPlayer = "public"

// playPaths are the human-mode paths PublicPlay opens: the page and its API.
// Keep them in step with the @play matcher in deploy/gcp/Caddyfile.
func isPlayPath(p string) bool {
	return p == "/live.html" || p == "/live" || (strings.HasPrefix(p, "/api/live/") && !strings.Contains(p, ".."))
}

// publicPrefixes are public directories (the piece images).
var publicPrefixes = []string{"/pieces/"}

// isPublic reports whether an anonymous request may reach the path: a safe
// method and an allowlisted path. Everything else is private.
func isPublic(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	if publicPaths[p] {
		return true
	}
	for _, pre := range publicPrefixes {
		if strings.HasPrefix(p, pre) && !strings.Contains(p, "..") {
			return true
		}
	}
	return false
}

// user is the name of the passcode the proxy accepted for this request, or "".
func user(r *http.Request) string { return playerLabel(r.Header.Get(UserHeader)) }

// loggedIn reports whether the request may use the private part. Without
// RequireLogin (a laptop, no proxy) everyone may, as before.
func (s *server) loggedIn(r *http.Request) bool {
	return !s.opts.RequireLogin || user(r) != ""
}

// canPlay reports whether the request may use human mode: logged in, or
// PublicPlay is on.
func (s *server) canPlay(r *http.Request) bool {
	return s.loggedIn(r) || s.opts.PublicPlay
}

// playerFor is the label a game started by this request carries: the
// passcode's name, PublicPlayer for anyone else when PublicPlay is on, or ""
// (a laptop).
func (s *server) playerFor(r *http.Request) string {
	if u := user(r); u != "" {
		return u
	}
	if s.opts.RequireLogin && s.opts.PublicPlay {
		return PublicPlayer
	}
	return ""
}

// mayPlayAs reports whether this request may make moves in a game started by
// player: only the same label may, so a public player cannot move, resign or
// spend the coach in a game someone started with their passcode. (Everyone
// with the game's ID may still watch it.)
func (s *server) mayPlayAs(r *http.Request, player string) bool {
	return !s.opts.RequireLogin || s.playerFor(r) == player
}

const loginRealm = `Basic realm="Observability Gambit: play the AI", charset="UTF-8"`

func denyLogin(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", loginRealm)
	w.Header().Set("Cache-Control", "no-store")
	fail(w, http.StatusUnauthorized, "login required: playing the AI is limited to people the owner has given a passcode")
}

// gate wraps the whole mux: default deny.
func (s *server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.opts.RequireLogin && !isPublic(r) && user(r) == "" && !(s.opts.PublicPlay && isPlayPath(r.URL.Path)) {
			denyLogin(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// private wraps one handler of human mode, so it stays locked even if the
// global gate were removed or the route were registered somewhere else.
func (s *server) private(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.canPlay(r) {
			denyLogin(w)
			return
		}
		h(w, r)
	}
}

// login is where the "Log in" button leads. Reaching it takes the passcode (the
// proxy asks for it; the gate refuses without it), so by the time this runs the
// browser has been given a chance to remember it. It sends the person on.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !safeNext(next) {
		next = "/"
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, next, http.StatusFound)
}

// safeNext allows only a path on this site: it starts with one slash and has no
// scheme, backslash or control characters.
func safeNext(n string) bool {
	if n == "" || n[0] != '/' || strings.HasPrefix(n, "//") || strings.ContainsAny(n, "\\\r\n\t") {
		return false
	}
	return true
}

// canSee reports whether a game may be shown to this request. A logged-in
// person sees every game, as before. An anonymous visitor sees only a game that
// came from the curated public folder, and never a human game or a player label.
func (s *server) canSee(g dataset.GameRecord, r *http.Request) bool {
	if s.loggedIn(r) {
		return true
	}
	return s.public[g.GameID] && g.Mode == "" && g.Player == ""
}
