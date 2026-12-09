// Package gcp holds the cloud deployment's scripts; this test checks the one
// that keeps the game limits across a redeploy (limits-env.sh).
package gcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// limitsEnv runs limits-env.sh with an old env file holding old, and returns
// its stdout lines and its stderr.
func limitsEnv(t *testing.T, old string, args ...string) ([]string, string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	path := filepath.Join(t.TempDir(), "gambit.env")
	if old != "" {
		if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bash, append([]string{"limits-env.sh", path}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("limits-env.sh: %v: %s", err, stderr.String())
	}
	return strings.Fields(string(out)), stderr.String()
}

var allUnset = []string{
	"GAMBIT_MAX_GAMES_PER_HOUR=", "GAMBIT_MAX_GAMES_PER_DAY=", "GAMBIT_MAX_SPEND_PER_DAY=", "GAMBIT_PUBLIC_PLAY=",
}

func equal(a, b []string) bool { return strings.Join(a, " ") == strings.Join(b, " ") }

// The failure this fixes: the caps were edited into the env file by hand, and
// the next boot rewrote the file without them. Now they are carried over.
func TestLimitsSurviveARewriteOfTheEnvFile(t *testing.T) {
	old := "GAMBIT_DOMAIN=gambit.example.org\nGAMBIT_RUN=cloud\nGAMBIT_MAX_GAMES_PER_HOUR=0\nGAMBIT_MAX_GAMES_PER_DAY=60\nGAMBIT_MAX_SPEND_PER_DAY=5\nGAMBIT_PUBLIC_PLAY=true\n"
	got, _ := limitsEnv(t, old, allUnset...)
	want := []string{"GAMBIT_MAX_GAMES_PER_HOUR=0", "GAMBIT_MAX_GAMES_PER_DAY=60", "GAMBIT_MAX_SPEND_PER_DAY=5", "GAMBIT_PUBLIC_PLAY=true"}
	if !equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// Running it again on its own output gives the same lines: boot after boot.
	again, _ := limitsEnv(t, strings.Join(got, "\n")+"\n", allUnset...)
	if !equal(again, want) {
		t.Errorf("second boot: got %v, want %v", again, want)
	}
}

func TestMetadataWinsOverTheOldFile(t *testing.T) {
	old := "GAMBIT_MAX_GAMES_PER_DAY=60\nGAMBIT_MAX_SPEND_PER_DAY=5\n"
	got, _ := limitsEnv(t, old, "GAMBIT_MAX_GAMES_PER_HOUR=10", "GAMBIT_MAX_GAMES_PER_DAY=40", "GAMBIT_MAX_SPEND_PER_DAY=2.50", "GAMBIT_PUBLIC_PLAY=false")
	want := []string{"GAMBIT_MAX_GAMES_PER_HOUR=10", "GAMBIT_MAX_GAMES_PER_DAY=40", "GAMBIT_MAX_SPEND_PER_DAY=2.50", "GAMBIT_PUBLIC_PLAY=false"}
	if !equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// With neither metadata nor an old value, nothing is written, so the compose
// defaults apply (a first boot).
func TestNothingSetMeansComposeDefaults(t *testing.T) {
	if got, _ := limitsEnv(t, "", allUnset...); len(got) != 0 {
		t.Errorf("first boot wrote %v, want nothing", got)
	}
	if got, _ := limitsEnv(t, "GAMBIT_DOMAIN=x\n", allUnset...); len(got) != 0 {
		t.Errorf("an old file without limits gave %v, want nothing", got)
	}
}

// Only plain values pass: the file is read by systemd and compose, never
// sourced, and a bad value falls back to the next source.
func TestBadValuesAreIgnored(t *testing.T) {
	old := "GAMBIT_MAX_GAMES_PER_DAY=$(reboot)\nGAMBIT_MAX_SPEND_PER_DAY=5\nGAMBIT_PUBLIC_PLAY=true\n"
	got, stderr := limitsEnv(t, old,
		"GAMBIT_MAX_GAMES_PER_HOUR=12; rm -rf /", "GAMBIT_MAX_GAMES_PER_DAY=",
		"GAMBIT_MAX_SPEND_PER_DAY=five", "GAMBIT_PUBLIC_PLAY=yes")
	want := []string{"GAMBIT_MAX_SPEND_PER_DAY=5", "GAMBIT_PUBLIC_PLAY=true"}
	if !equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for _, key := range []string{"GAMBIT_MAX_GAMES_PER_HOUR", "GAMBIT_MAX_GAMES_PER_DAY", "GAMBIT_MAX_SPEND_PER_DAY", "GAMBIT_PUBLIC_PLAY"} {
		if !strings.Contains(stderr, key) {
			t.Errorf("no message about the bad %s: %s", key, stderr)
		}
	}
	for _, v := range []string{"5", "0", "12.5", "0.25"} {
		if got, _ := limitsEnv(t, "", "GAMBIT_MAX_SPEND_PER_DAY="+v); !equal(got, []string{"GAMBIT_MAX_SPEND_PER_DAY=" + v}) {
			t.Errorf("spend %q: got %v", v, got)
		}
	}
	for _, v := range []string{"-1", "1e3", "1.234", ".5"} {
		if got, _ := limitsEnv(t, "", "GAMBIT_MAX_SPEND_PER_DAY="+v); len(got) != 0 {
			t.Errorf("spend %q accepted: %v", v, got)
		}
	}
}

func TestUnknownSettingIsAnError(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if err := exec.Command(bash, "limits-env.sh", "/nonexistent", "GAMBIT_DOMAIN=evil").Run(); err == nil {
		t.Error("an unknown setting was accepted")
	}
}

// The startup script calls the helper with every limit, and the compose file
// passes each of them to the game server, with the defaults the README lists.
func TestStartupScriptAndComposeUseEveryLimit(t *testing.T) {
	startup, err := os.ReadFile("startup-script.sh")
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile("docker-compose.prod.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(startup), "deploy/gcp/limits-env.sh /etc/gambit/gambit.env") {
		t.Error("startup-script.sh does not keep the limits through limits-env.sh")
	}
	if strings.Contains(string(startup), "cat >/etc/gambit/gambit.env") {
		t.Error("startup-script.sh still overwrites the env file before reading the old limits")
	}
	for _, c := range []struct{ key, flag string }{
		{"GAMBIT_MAX_GAMES_PER_HOUR", "--max-games-per-hour ${GAMBIT_MAX_GAMES_PER_HOUR:-10}"},
		{"GAMBIT_MAX_GAMES_PER_DAY", "--max-games-per-day ${GAMBIT_MAX_GAMES_PER_DAY:-40}"},
		{"GAMBIT_MAX_SPEND_PER_DAY", "--max-spend-per-day ${GAMBIT_MAX_SPEND_PER_DAY:-5}"},
		{"GAMBIT_PUBLIC_PLAY", "--public-play=${GAMBIT_PUBLIC_PLAY:-true}"},
	} {
		if !strings.Contains(string(startup), `"`+c.key+`=$`) {
			t.Errorf("startup-script.sh does not pass %s to limits-env.sh", c.key)
		}
		if !strings.Contains(string(compose), c.flag) {
			t.Errorf("docker-compose.prod.yaml lacks %q", c.flag)
		}
	}
	if !strings.Contains(string(compose), "--limits-file /app/data/limits.json") {
		t.Error("docker-compose.prod.yaml does not keep the counters in the data volume")
	}
}
