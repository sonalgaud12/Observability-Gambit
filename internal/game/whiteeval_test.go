package game

import (
	"testing"

	"github.com/sonalgaud12/observability-gambit/internal/engine"
)

// WhiteEval flips the mover's evaluation to White's point of view and
// reads a mate distance out of the engine's mate score.
func TestWhiteEval(t *testing.T) {
	cases := []struct {
		name         string
		ply, moverCP int
		cp, mate     int
	}{
		{"white moved, white ahead", 1, 35, 35, 0},
		{"black moved, black ahead", 2, 120, -120, 0},
		{"black moved, black behind", 2, -80, 80, 0},
		{"white mates in 3", 5, engine.MateCP - 3, engine.MateCP - 3, 3},
		{"black mates in 2 (black moved)", 4, engine.MateCP - 2, -(engine.MateCP - 2), -2},
		{"white moved into a mate for black in 2", 3, -(engine.MateCP - 2), -(engine.MateCP - 2), -2},
		{"checkmate delivered by white", 7, engine.MateCP, engine.MateCP, 0},
		{"start position", 0, 0, 0, 0},
	}
	for _, c := range cases {
		cp, mate := WhiteEval(c.ply, c.moverCP)
		if cp != c.cp || mate != c.mate {
			t.Errorf("%s: WhiteEval(%d, %d) = (%d, %d), want (%d, %d)", c.name, c.ply, c.moverCP, cp, mate, c.cp, c.mate)
		}
	}
}
