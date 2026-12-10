#!/usr/bin/env python3
"""End-to-end check of the prod stack on a laptop (mock model, no API spend):
the public part and the locked part (no login: the pages, the curated games and, with public play,
the AI under a "public" label; 401 on the login, Grafana and any path that is not listed), two passcodes, the one-game lock, SSE through Caddy,
both model options, the passcode label on traces, trace links in Grafana Explore on Tempo, the idle
timeout, the allow-list.

usage: e2e.py DIR   DIR holds pass.sonal and pass.nic (written by local-test.sh);
                    E2E_PORT is Caddy's https port (default 28443);
                    the stack needs GAMBIT_IDLE_TIMEOUT=20s;
                    E2E_PUBLIC_ONLY=1 runs only the checks that need no game and no Tempo;
                    E2E_NO_TEMPO=1 plays the games but skips the Tempo and trace-link checks;
                    E2E_PUBLIC_PLAY=0 when the stack runs with GAMBIT_PUBLIC_PLAY=false
                    (default 1: anyone may play, as docker-compose.prod.yaml defaults to).
"""
import base64, http.client, json, ssl, sys, time, threading

S = sys.argv[1]
PASS = {n: open(f"{S}/pass.{n}").read().strip() for n in ("sonal", "nic")}
CTX = ssl._create_unverified_context()
import os
HOST = "gambit.localhost"; PORT = int(os.environ.get("E2E_PORT", "28443"))
PUBLIC_PLAY = os.environ.get("E2E_PUBLIC_PLAY", "1") != "0"
ok = True

def check(name, cond, extra=""):
    global ok
    print(("PASS " if cond else "FAIL ") + name + (f"  {extra}" if extra else ""), flush=True)
    ok = ok and bool(cond)

def req(user, method, path, body=None, host=HOST, headers=None):
    c = http.client.HTTPSConnection(host, PORT, context=CTX, timeout=30)
    h = {"Content-Type": "application/json", "Origin": "https://" + HOST + ("" if PORT == 443 else f":{PORT}")}
    if user:
        h["Authorization"] = "Basic " + base64.b64encode(f"{user}:{PASS[user]}".encode()).decode()
    h.update(headers or {})
    c.request(method, path, json.dumps(body) if body is not None else None, h)
    r = c.getresponse(); data = r.read()
    try: j = json.loads(data)
    except Exception: j = data
    return r.status, j, r

def sse(user, gid, sink, stop):
    """Read the event stream through Caddy, recording (arrival time, event type)."""
    c = http.client.HTTPSConnection(HOST, PORT, context=CTX, timeout=120)
    h = {"Authorization": "Basic " + base64.b64encode(f"{user}:{PASS[user]}".encode()).decode()}
    c.request("GET", f"/api/live/events?id={gid}", headers=h)
    r = c.getresponse()
    sink.append(("status", r.status, r.getheader("Content-Type")))
    typ = None
    while not stop.is_set():
        line = r.fp.readline().decode()
        if not line: break
        line = line.strip()
        if line.startswith("event:"): typ = line[6:].strip()
        elif line.startswith("data:") and typ:
            sink.append((time.time(), typ, json.loads(line[5:])))

def events(user, gid):
    return req(user, "GET", f"/api/live/state?id={gid}")[1]["events"]

def wait_ev(user, gid, typ, timeout=60, pred=None):
    end = time.time() + timeout
    while time.time() < end:
        for e in events(user, gid):
            if e["type"] == typ and (pred is None or pred(e["data"])): return e["data"]
        time.sleep(0.3)
    return None

def play_one(user, model, label):
    st, out, _ = req(user, "POST", "/api/live/new", {"human_color": "white", "model": model})
    check(f"{user} starts a game with {model}", st == 200, str(out)); gid = out["id"]
    sink, stop = [], threading.Event()
    threading.Thread(target=sse, args=(user, gid, sink, stop), daemon=True).start()
    started = wait_ev(user, gid, "game_started")
    check(f"{user}: game_started names the model and the player", started["model_id"] == model and started["player"] == user, f'{started["model"]} / {started["player"]}')
    wait_ev(user, gid, "human_turn")
    # second browser, other passcode, while this game runs -> 409
    other = "nic" if user == "sonal" else "sonal"
    st2, out2, _ = req(other, "POST", "/api/live/new", {"model": model})
    check(f"{other} is refused while {user} is playing (409)", st2 == 409, f"{st2} {out2}")
    # a client cannot pick its own label
    st3, out3, _ = req(other, "POST", "/api/live/new", {}, headers={"X-Gambit-User": "spoofed"})
    check("a spoofed X-Gambit-User does not matter (still 409)", st3 == 409)
    traces = []
    for mv in ("e2e4", "d2d4"):
        st, out, _ = req(user, "POST", "/api/live/move", {"id": gid, "move": mv})
        check(f"{user} plays {mv}", st == 200, str(out))
        moved = wait_ev(user, gid, "agent_moved", pred=lambda d, n=len(traces) + 1: d["ply"] == 2 * n)
        check("agent moved", moved is not None)
        traces.append(moved["trace_id"])
        wait_ev(user, gid, "agent_graded", pred=lambda d, n=len(traces): d["ply"] == 2 * n)
        wait_ev(user, gid, "human_turn", pred=lambda d, n=len(traces): d["ply"] == 2 * n + 1)
    req(user, "POST", "/api/live/resign", {"id": gid})
    wait_ev(user, gid, "game_saved")
    time.sleep(1); stop.set()
    kinds = [s[1] for s in sink if s[0] != "status"]
    check("SSE streamed through Caddy", sink[0][1] == 200 and "text/event-stream" in (sink[0][2] or "") and "agent_moved" in kinds and "game_over" in kinds, str(sink[0]))
    # streaming, not buffered: each agent_moved reached the browser before the next human move
    arrivals = [s[0] for s in sink if s[0] != "status" and s[1] == "agent_moved"]
    check("SSE events arrive as they happen", len(arrivals) == 2 and arrivals[1] - arrivals[0] > 0.0)
    return gid, traces

def tempo_trace(user, tid, wait=60):
    """Fetch the trace the way Explore does: Grafana's datasource proxy to Tempo."""
    end = time.time() + wait
    while time.time() < end:
        st, j, _ = req(user, "GET", f"/api/datasources/proxy/uid/tempo/api/traces/{tid}",
                       host=f"dash.{HOST}", headers={"Accept": "application/json"})
        if st == 200 and isinstance(j, dict) and (j.get("batches") or j.get("resourceSpans")): return j
        time.sleep(3)
    return None

def spans_of(tr):
    out = []
    for b in tr.get("batches") or tr.get("resourceSpans") or []:
        for ss in b.get("scopeSpans") or b.get("instrumentationLibrarySpans") or []:
            out.extend(ss.get("spans", []))
    return out

def tag(span, k):
    for t in span.get("attributes", []):
        if t["key"] == k:
            v = t["value"]
            return next(iter(v.values()))

# --- the public part and the locked part -------------------------------------------------------
PUBLIC_PAGES = ["/", "/replay.html", "/tutorial.html", "/results.html", "/login.html",
                "/og.css", "/og.js", "/faro.js", "/pieces/wK.svg", "/api/config", "/api/games"]
# Human mode: everything that can reach a model and the page that leads to it. Locked unless
# public play is on; then open (an unknown game is 404, not 401).
PLAY = [("POST", "/api/live/move", {"id": "x", "move": "e2e4"}),
        ("POST", "/api/live/coach", {"id": "x", "ply": 1}), ("POST", "/api/live/resign", {"id": "x"}),
        ("GET", "/api/live/state?id=x", None), ("GET", "/api/live/events?id=x", None),
        ("GET", "/live.html", None), ("GET", "/api/live/", None)]
# Always locked: the login itself and paths nobody has listed.
ALWAYS_LOCKED = [("GET", "/login", None), ("GET", "/api/added-later", None),
                 ("POST", "/api/games", {}), ("GET", "/games.jsonl", None)]
LOCKED = ALWAYS_LOCKED + ([] if PUBLIC_PLAY else PLAY + [("POST", "/api/live/new", {"human_color": "white"})])

def curated_ids():
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "public-data", "games.jsonl")
    return {json.loads(l)["game_id"] for l in open(path) if l.strip()}

def compressed_stream_check(gid):
    """A real stream, asked for with zstd: it must arrive uncompressed and the first event must come promptly."""
    c = http.client.HTTPSConnection(HOST, PORT, context=CTX, timeout=10)
    c.request("GET", f"/api/live/events?id={gid}", headers={"Accept-Encoding": "zstd, gzip"})
    r = c.getresponse()
    check("the event stream is never compressed", r.getheader("Content-Encoding") is None, str(r.getheader("Content-Encoding")))
    got = False
    try:
        while True:
            line = r.fp.readline().decode()
            if not line: break
            if line.startswith("event:"): got = True; break
    except Exception as e:
        print("  no event within 10s:", e, flush=True)
    check("the first event arrives promptly with Accept-Encoding: zstd", got)
    c.close()

def public_checks():
    print("-- public part: no login --", flush=True)
    for p in PUBLIC_PAGES:
        st, _, r = req(None, "GET", p)
        check(f"anonymous GET {p} is public (200)", st == 200, str(st))
    st, _, r = req(None, "GET", "/index.html")
    check("anonymous GET /index.html is public (redirects to /)", st in (200, 301), str(st))
    st, _, r = req(None, "GET", "/replay.html")
    check("a public page is cacheable (Cache-Control: public)", "public" in (r.getheader("Cache-Control") or ""))
    st, _, r = req(None, "GET", "/replay.html", headers={"Accept-Encoding": "gzip"})
    check("public pages are compressed", r.getheader("Content-Encoding") == "gzip", str(r.getheader("Content-Encoding")))
    for method, path, body in LOCKED:
        st, out, r = req(None, method, path, body)
        check(f"anonymous {method} {path} is refused (401)", st == 401, str(st))
        check(f"  and asks for a passcode", bool(r.getheader("WWW-Authenticate")) or st != 401)
    st, _, _ = req(None, "GET", "/", host=f"dash.{HOST}")
    check("anonymous dash. (Grafana) is refused (401)", st == 401, str(st))
    st, _, _ = req(None, "GET", "/healthz")
    check("anonymous /healthz still works", st == 200)
    # a wrong passcode is refused, not quietly treated as anonymous
    c = http.client.HTTPSConnection(HOST, PORT, context=CTX, timeout=30)
    c.request("GET", "/api/games", headers={"Authorization": "Basic " + base64.b64encode(b"nic:wrong").decode()})
    check("a wrong passcode on the game list is refused (401)", c.getresponse().status == 401)
    if PUBLIC_PLAY:
        for method, path, body in PLAY:
            st, _, _ = req(None, method, path, body)
            check(f"public play: anonymous {method} {path} is let through (not 401)", st != 401, str(st))
        # a client cannot claim a passcode's label: its game is labelled "public"
        st, out, _ = req(None, "POST", "/api/live/new", {}, headers={"X-Gambit-User": "nic"})
        check("public play: an anonymous game starts", st == 200, f"{st} {out}")
        if st == 200:
            started = wait_ev(None, out["id"], "game_started", timeout=20)
            check("  and a spoofed X-Gambit-User is labelled public, not nic", started and started.get("player") == "public", str(started and started.get("player")))
            compressed_stream_check(out["id"])
            st, _, _ = req("nic", "POST", "/api/live/resign", {"id": out["id"]})
            check("  a passcode cannot play in a public player's game (403)", st == 403, str(st))
            req(None, "POST", "/api/live/resign", {"id": out["id"]})
            wait_ev(None, out["id"], "game_over", timeout=30)
    else:
        # a client cannot claim to be logged in
        st, _, _ = req(None, "POST", "/api/live/new", {}, headers={"X-Gambit-User": "nic"})
        check("a spoofed X-Gambit-User cannot start a game (401)", st == 401, str(st))
    st, anon, _ = req(None, "GET", "/api/games")
    st2, spoof, _ = req(None, "GET", "/api/games", headers={"X-Gambit-User": "nic"})
    check("a spoofed X-Gambit-User does not widen the game list", st == 200 and anon == spoof)
    # the anonymous game list is the curated set, with no human games and no labels
    ids = {g["game_id"] for g in anon}
    check("anonymous game list is exactly the curated games", ids == curated_ids(), f"{len(ids)} games")
    raw = json.dumps(anon)
    check("anonymous game list has no player label and no human game", '"player"' not in raw and '"mode"' not in raw)
    st, cfg, _ = req(None, "GET", "/api/config")
    if PUBLIC_PLAY:
        check("anonymous config: AI open to all, no trace link", cfg.get("live") is not None and cfg.get("live_locked") is False and cfg["auth"].get("public_play") is True and cfg.get("trace_url") == "", str(cfg.get("live_locked")))
    else:
        check("anonymous config: AI locked, no trace link", cfg.get("live") is None and cfg.get("live_locked") is True and cfg.get("trace_url") == "", str(cfg.get("live_locked")))
    st, _, _ = req(None, "GET", "/api/game?id=" + sorted(ids)[0])
    check("an anonymous visitor can open a curated game", st == 200)
    st, _, _ = req(None, "GET", "/api/game?id=nope")
    check("an unknown game is 404", st == 404)
    st, cfg, _ = req("nic", "GET", "/api/config")
    check("logged in: human mode is on and the passcode name is shown", cfg.get("live") is not None and cfg.get("live_locked") is False and cfg["auth"]["user"] == "nic")
    st, mine, _ = req("nic", "GET", "/api/games")
    check("logged in: the curated games are still there", ids <= {g["game_id"] for g in mine})

def human_games_hidden(gids):
    print("-- a finished human game stays out of the public list --", flush=True)
    st, anon, _ = req(None, "GET", "/api/games")
    st2, mine, _ = req("nic", "GET", "/api/games")
    anon_ids, my_ids = {g["game_id"] for g in anon}, {g["game_id"] for g in mine}
    for gid in gids:
        check(f"human game {gid}: not in the anonymous list", gid not in anon_ids)
        check(f"human game {gid}: in the logged-in list", gid in my_ids)
        st, _, _ = req(None, "GET", "/api/game?id=" + gid)
        check(f"human game {gid}: anonymous GET /api/game is 404", st == 404, str(st))
        st, _, _ = req("nic", "GET", "/api/game?id=" + gid)
        check(f"human game {gid}: a logged-in person can replay it", st == 200, str(st))
    labels = {g.get("player") for g in mine if g["game_id"] in gids}
    check("logged in: the player labels are kept", labels == {"sonal", "nic"}, str(labels))
    check("no passcode name appears as a player in anything anonymous", not any(g.get("player") for g in anon))

def main():
    public_checks()
    if os.environ.get("E2E_PUBLIC_ONLY"):
        print("RESULT", "ALL PASS" if ok else "FAILURES")
        sys.exit(0 if ok else 1)
    games = {}
    games["sonal"] = play_one("sonal", "luna-6", "sonal")
    time.sleep(2)
    games["nic"] = play_one("nic", "haiku-5.5", "nic")

    if not os.environ.get("E2E_NO_TEMPO"):  # a harness with no Tempo and no Grafana skips the trace checks
        print("-- waiting for the Collector's batch, then Tempo --", flush=True)
        for user, want_model in (("sonal", "mock-gpt-6-luna"), ("nic", "mock-claude-haiku-5-5")):
            gid, traces = games[user]
            tr = tempo_trace(user, traces[0])
            check(f"trace link target for {user}'s move is stored in Tempo", tr is not None, traces[0])
            if tr:
                sp = spans_of(tr)
                root = [s for s in sp if s["name"] == "chess.move"][0]
                dec = [s for s in sp if s["name"].startswith("invoke_agent")][0]
                check(f"  gambit.player.label = {user} on root and decision span", tag(root, "gambit.player.label") == user and tag(dec, "gambit.player.label") == user)
                check(f"  gen_ai.request.model = {want_model}", tag(root, "gen_ai.request.model") == want_model and tag(dec, "gen_ai.request.model") == want_model)
                check("  gambit.run.mode = human", tag(root, "gambit.run.mode") == "human")
        # the trace URL the UI was given
        st, cfg, _ = req("nic", "GET", "/api/config")
        tu = cfg["trace_url"]
        check("trace_url opens Grafana Explore on the Tempo datasource", tu.startswith(f"https://dash.{HOST}:{PORT}/explore?") or tu.startswith(f"https://dash.{HOST}/explore?"), tu)
        check("trace_url carries the trace id and a from/to range", tu.count("{trace_id}") == 1 and "{from}" in tu and "{to}" in tu, tu)


    human_games_hidden([games["sonal"][0], games["nic"][0]])

    # idle timeout (20s in this test): start, never move, the slot frees itself
    st, out, _ = req("sonal", "POST", "/api/live/new", {})
    gid = out["id"]
    over = wait_ev("sonal", gid, "game_over", timeout=40)
    check("idle game ends by itself (IdleTimeout)", over and over["method"] == "IdleTimeout", str(over))
    st, out, _ = req("nic", "POST", "/api/live/new", {"model": "luna-6"})
    check("slot is free again after the idle game", st == 200, f"{st} {out}")
    req("nic", "POST", "/api/live/resign", {"id": out["id"]})
    # model outside the allow-list
    time.sleep(2)
    st, out, _ = req("nic", "POST", "/api/live/new", {"model": "gpt-4o"})
    check("a model outside the allow-list is refused", st == 400, f"{st} {out}")
    # cross-origin through the proxy
    st, out, _ = req("nic", "POST", "/api/live/new", {}, headers={"Origin": "https://evil.example"})
    check("cross-origin POST refused through Caddy", st == 403, str(st))
    print("RESULT", "ALL PASS" if ok else "FAILURES")
    sys.exit(0 if ok else 1)

main()
