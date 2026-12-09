package game

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// The daily spend limit, and the file that keeps the limits' counters across
// a restart.
//
// Every model call a live game makes (the agent's moves and the coach) is
// priced from its token counts at the model's list price (Price), and added to
// today's total (a UTC calendar day). Once the total reaches
// LiveConfig.MaxSpendPerDayUSD, new AI games are refused until 00:00 UTC
// (ErrSpendLimit); a game already running goes on, still bounded by its own
// token budget, and a Stockfish game is never refused (it calls no model).
//
// It is an estimate, a safety net under the provider-side limits: it sees only
// this server's calls, prices at list price, and counts a move only once the
// agent has answered.

// Price is a model's list price in US dollars per million tokens. Reasoning
// tokens are part of the output tokens, as both providers bill them.
type Price struct {
	InputPerMTok  float64
	OutputPerMTok float64
}

// Cost is the estimated price of one call, in dollars.
func (p Price) Cost(in, out int) float64 {
	return (float64(in)*p.InputPerMTok + float64(out)*p.OutputPerMTok) / 1e6
}

// ErrSpendLimit: today's estimated spend reached MaxSpendPerDayUSD. The error
// wraps this value and says when new AI games start again.
var ErrSpendLimit = errors.New("today's AI budget is used up")

// SpendLimitError is the error behind ErrSpendLimit.
type SpendLimitError struct {
	LimitUSD   float64
	RetryAfter time.Duration // until 00:00 UTC
	Stockfish  bool          // a Stockfish game is still possible
}

func (e *SpendLimitError) Error() string {
	msg := fmt.Sprintf("%s (the limit is $%.2f a day): new games against the AI start again at 00:00 UTC, in about %s",
		ErrSpendLimit, e.LimitUSD, e.RetryAfter)
	if e.Stockfish {
		msg += "; you can still play Stockfish"
	}
	return msg
}

func (e *SpendLimitError) Unwrap() error { return ErrSpendLimit }

// limitsState is what the limits file holds: the recent game starts (for the
// games-per-hour and -per-day caps) and today's estimated spend.
type limitsState struct {
	Starts   []time.Time `json:"starts"`
	SpendDay string      `json:"spend_day"` // YYYY-MM-DD, UTC
	SpentUSD float64     `json:"spent_usd"`
}

func spendDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// untilMidnightUTC is the wait until the next UTC day, rounded up to a minute.
func untilMidnightUTC(now time.Time) time.Duration {
	u := now.UTC()
	next := time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
	return (next.Sub(u) + time.Minute - 1).Truncate(time.Minute)
}

// loadLimits reads the limits file. A missing file is a fresh start; an
// unreadable one is logged and replaced, so a damaged file cannot stop the
// server from starting. The caller holds no lock (NewLive).
func (l *Live) loadLimits() {
	path := l.cfg.LimitsFile
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var st limitsState
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err != nil {
		log.Printf("live: limits file %s is unreadable (%v); starting the counters from zero", path, err)
		return
	}
	now := l.now()
	cut := now.Add(-24 * time.Hour)
	for _, t := range st.Starts {
		if t.After(cut) && !t.After(now) {
			l.starts = append(l.starts, t)
		}
	}
	if st.SpendDay == spendDay(now) {
		l.spendDay, l.spentUSD = st.SpendDay, st.SpentUSD
	}
}

// saveLimits writes the limits file (write a temporary file, then rename, so
// a crash never leaves half a file). The caller holds l.mu.
func (l *Live) saveLimits() {
	path := l.cfg.LimitsFile
	if path == "" {
		return
	}
	b, err := json.Marshal(limitsState{Starts: l.starts, SpendDay: l.spendDay, SpentUSD: l.spentUSD})
	if err == nil {
		err = writeFileAtomic(path, b)
	}
	if err != nil && !l.saveFailed {
		log.Printf("live: cannot save the limits file %s: %v (the counters stay in memory)", path, err)
	}
	l.saveFailed = err != nil
}

func writeFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".limits-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// rollSpend starts a new day's total when the UTC day has changed. The caller
// holds l.mu.
func (l *Live) rollSpend(now time.Time) {
	if d := spendDay(now); d != l.spendDay {
		l.spendDay, l.spentUSD = d, 0
	}
}

// spendLimit refuses a new AI game once today's spend reached the limit. The
// caller holds l.mu.
func (l *Live) spendLimit() error {
	if l.cfg.MaxSpendPerDayUSD <= 0 {
		return nil
	}
	now := l.now()
	l.rollSpend(now)
	if l.spentUSD < l.cfg.MaxSpendPerDayUSD {
		return nil
	}
	return &SpendLimitError{LimitUSD: l.cfg.MaxSpendPerDayUSD, RetryAfter: untilMidnightUTC(now), Stockfish: l.cfg.StockfishOpponent}
}

// addSpend adds one model call to today's total.
func (l *Live) addSpend(p Price, in, out int) {
	c := p.Cost(in, out)
	if c <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollSpend(l.now())
	before := l.spentUSD
	l.spentUSD += c
	if lim := l.cfg.MaxSpendPerDayUSD; lim > 0 && before < lim && l.spentUSD >= lim {
		log.Printf("live: today's estimated spend reached the $%.2f limit: new AI games are refused until 00:00 UTC", lim)
	}
	l.saveLimits()
}

// SpentToday is today's estimated spend in dollars (UTC day).
func (l *Live) SpentToday() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollSpend(l.now())
	return l.spentUSD
}
