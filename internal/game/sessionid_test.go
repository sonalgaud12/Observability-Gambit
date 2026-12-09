package game

import (
	"regexp"
	"testing"
	"time"
)

func TestNewSessionID(t *testing.T) {
	at := time.Date(2026, 12, 9, 16, 30, 0, 0, time.UTC)
	a, b := newSessionID(at, 1), newSessionID(at, 1)
	re := regexp.MustCompile(`^h20261209T163000-0001-[0-9a-f]{16}$`)
	for _, id := range []string{a, b} {
		if !re.MatchString(id) {
			t.Fatalf("unexpected id %q", id)
		}
	}
	if a == b {
		t.Fatalf("two ids are identical: %q", a)
	}
}
