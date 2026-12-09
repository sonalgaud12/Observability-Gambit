package game

import (
	"encoding/json"
	"errors"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPriceCost(t *testing.T) {
	p := Price{InputPerMTok: 0.10, OutputPerMTok: 0.50}
	if got := p.Cost(1_000_000, 1_000_000); math.Abs(got-0.60) > 1e-9 {
		t.Errorf("Cost(1M, 1M) = %v, want 0.60", got)
	}
	if got := p.Cost(1720, 1899); math.Abs(got-0.0011215) > 1e-9 { // one measured Haiku move
		t.Errorf("Cost(one move) = %v", got)
	}
	if got := (Price{}).Cost(1e6, 1e6); got != 0 {
		t.Errorf("a zero price costs %v", got)
	}
}

func TestUntilMidnightUTC(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		want time.Duration
	}{
		{time.Date(2026, 12, 9, 20, 40, 0, 0, time.UTC), 3*time.Hour + 20*time.Minute},
		{time.Date(2026, 12, 9, 23, 59, 30, 0, time.UTC), time.Minute},
		{time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), 24 * time.Hour},
		// 08:00 in Tokyo is 23:00 UTC: the day rolls over at 09:00 there.
		{time.Date(2026, 12, 10, 8, 0, 0, 0, time.FixedZone("JST", 9*3600)), time.Hour},
	} {
		if got := untilMidnightUTC(c.now); got != c.want {
			t.Errorf("untilMidnightUTC(%s) = %s, want %s", c.now, got, c.want)
		}
	}
}

// pricedModels is twoModels with a price on each, so the mock's token counts
// cost something.
func pricedModels(p Price) []ModelChoice {
	ms := twoModels()
	for i := range ms {
		ms[i].Price = p
	}
	return ms
}

// playOneAgentMove starts a game, plays one human move, waits for the agent's
// answer and ends the game.
func playOneAgentMove(t *testing.T, l *Live, o StartOptions) {
	t.Helper()
	s, err := l.Start(o)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	turn := waitFor(t, s, 0, "human_turn", nil)
	if _, err := s.Submit("e2e4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, turn.ID, "agent_moved", nil)
	s.Abort()
	<-s.Done()
}

func TestSpendLimitRefusesNewAIGamesUntilMidnight(t *testing.T) {
	// A price so high that one agent move goes over a $1 limit.
	f := newLive(t, func(c *LiveConfig) {
		c.Models = pricedModels(Price{InputPerMTok: 1e6, OutputPerMTok: 1e6})
		c.MaxSpendPerDayUSD = 1
		c.NoCoach = true
	})
	now := time.Date(2026, 12, 9, 22, 30, 0, 0, time.UTC)
	f.live.now = func() time.Time { return now }

	if got := f.live.Info().SpendLimitUSD; got != 1 {
		t.Errorf("Info().SpendLimitUSD = %v", got)
	}
	playOneAgentMove(t, f.live, StartOptions{})
	if f.live.SpentToday() < 1 {
		t.Fatalf("spent %v after a move priced over the limit", f.live.SpentToday())
	}

	_, err := f.live.Start(StartOptions{Model: "luna-6"})
	if !errors.Is(err, ErrSpendLimit) {
		t.Fatalf("start over the limit: err = %v, want ErrSpendLimit", err)
	}
	var sl *SpendLimitError
	if !errors.As(err, &sl) || sl.RetryAfter != 90*time.Minute {
		t.Errorf("retry after = %+v, want 1h30m (until 00:00 UTC)", sl)
	}
	for _, want := range []string{"$1.00 a day", "00:00 UTC", "1h30m"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message %q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "Stockfish") {
		t.Errorf("offers Stockfish on a server without it: %v", err)
	}

	now = now.Add(90 * time.Minute) // a new UTC day
	if got := f.live.SpentToday(); got != 0 {
		t.Errorf("spend did not reset at midnight UTC: %v", got)
	}
	s, err := f.live.Start(StartOptions{})
	if err != nil {
		t.Fatalf("start the next day: %v", err)
	}
	s.Abort()
	<-s.Done()
}

func TestSpendLimitCountsTheCoach(t *testing.T) {
	f := newLive(t, func(c *LiveConfig) {
		c.Models = pricedModels(Price{InputPerMTok: 1, OutputPerMTok: 1})
	})
	s, err := f.live.Start(StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	turn := waitFor(t, s, 0, "human_turn", nil)
	if _, err := s.Submit("e2e4"); err != nil {
		t.Fatal(err)
	}
	moved := waitFor(t, s, turn.ID, "agent_moved", nil)
	comment := waitFor(t, s, 0, "coach_comment", nil)
	s.Abort()
	<-s.Done()

	agentUSD := Price{1, 1}.Cost(int(moved.data["input_tokens"].(float64)), int(moved.data["output_tokens"].(float64)))
	coachUSD := Price{1, 1}.Cost(int(comment.data["input_tokens"].(float64)), int(comment.data["output_tokens"].(float64)))
	if coachUSD <= 0 {
		t.Fatalf("the mock coach reported no tokens: %v", comment.data)
	}
	if got := f.live.SpentToday(); got < agentUSD+coachUSD-1e-12 {
		t.Errorf("spent %v, want at least the agent's %v plus the coach's %v", got, agentUSD, coachUSD)
	}
}

func TestSpendLimitNeverRefusesStockfish(t *testing.T) {
	f := newLive(t, func(c *LiveConfig) {
		c.Models = pricedModels(Price{InputPerMTok: 1e6, OutputPerMTok: 1e6})
		c.MaxSpendPerDayUSD = 1
		c.NoCoach = true
		c.StockfishOpponent = true
		c.NewEngineOpponent = func(int, int) (Opponent, error) {
			return &randomOpponent{rng: rand.New(rand.NewSource(3))}, nil
		}
	})
	playOneAgentMove(t, f.live, StartOptions{})
	_, err := f.live.Start(StartOptions{})
	if !errors.Is(err, ErrSpendLimit) {
		t.Fatalf("AI game over the limit: err = %v", err)
	}
	if !strings.Contains(err.Error(), "you can still play Stockfish") {
		t.Errorf("the message does not point to Stockfish: %v", err)
	}
	s, err := f.live.Start(StartOptions{Model: StockfishModelID})
	if err != nil {
		t.Fatalf("Stockfish refused by the spend limit: %v", err)
	}
	s.Abort()
	<-s.Done()
}

func TestSpendLimitOffByDefault(t *testing.T) {
	f := newLive(t, func(c *LiveConfig) {
		c.Models = pricedModels(Price{InputPerMTok: 1e6, OutputPerMTok: 1e6})
		c.NoCoach = true
	})
	playOneAgentMove(t, f.live, StartOptions{})
	playOneAgentMove(t, f.live, StartOptions{}) // no limit: still allowed
	if f.live.Info().SpendLimitUSD != 0 {
		t.Error("a spend limit is on by default")
	}
}

// The limits file keeps the game starts and today's spend, so a restart does
// not reset the caps.
func TestLimitsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cfg := func(c *LiveConfig) {
		c.Models = pricedModels(Price{InputPerMTok: 1, OutputPerMTok: 1})
		c.MaxGamesPerDay = 2
		c.MaxSpendPerDayUSD = 100
		c.LimitsFile = path
		c.NoCoach = true
	}
	first := newLive(t, cfg)
	first.live.now = func() time.Time { return now }
	playOneAgentMove(t, first.live, StartOptions{})
	spent := first.live.SpentToday()
	if spent <= 0 {
		t.Fatal("no spend recorded")
	}

	var st limitsState
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &st); err != nil || len(st.Starts) != 1 || st.SpendDay != "2026-12-09" {
		t.Fatalf("limits file = %s (%v)", b, err)
	}

	// A new server on the same file: NewLive reads it with the real clock, so
	// load it again under the test clock.
	second := newLive(t, cfg)
	second.live.now = func() time.Time { return now.Add(time.Hour) }
	second.live.starts, second.live.spendDay, second.live.spentUSD = nil, "", 0
	second.live.loadLimits()
	if got := second.live.SpentToday(); math.Abs(got-spent) > 1e-12 {
		t.Errorf("spent after restart = %v, want %v", got, spent)
	}
	playOneAgentMove(t, second.live, StartOptions{}) // the second game of the day
	if _, err := second.live.Start(StartOptions{}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third game of the day after a restart: err = %v, want ErrRateLimited", err)
	}

	// The next UTC day the spend starts again from zero, while the starts of
	// the last 24 hours still count.
	third := newLive(t, cfg)
	third.live.now = func() time.Time { return now.Add(15 * time.Hour) } // 01:00 UTC the next day
	third.live.starts, third.live.spendDay, third.live.spentUSD = nil, "", 0
	third.live.loadLimits()
	if got := third.live.SpentToday(); got != 0 {
		t.Errorf("yesterday's spend carried into a new day: %v", got)
	}
	if n := len(third.live.starts); n != 2 {
		t.Errorf("starts in the last 24 h after a restart = %d, want 2", n)
	}
}

func TestDamagedLimitsFileStartsFromZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newLive(t, func(c *LiveConfig) { c.LimitsFile = path; c.MaxGamesPerDay = 1 })
	s, err := f.live.Start(StartOptions{})
	if err != nil {
		t.Fatalf("a damaged limits file stopped the server: %v", err)
	}
	s.Abort()
	<-s.Done()
	b, _ := os.ReadFile(path)
	var st limitsState
	if err := json.Unmarshal(b, &st); err != nil || len(st.Starts) != 1 {
		t.Errorf("the damaged file was not replaced: %s", b)
	}
}
