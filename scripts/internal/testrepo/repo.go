// Package testrepo creates isolated Git checkouts for command tests.
package testrepo

import (
	"os"
	"os/exec"
	"testing"
)

// Checkout switches to a committed, minimal module for the duration of t.
func Checkout(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable in package build")
	}
	t.Chdir(t.TempDir())
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	if err := os.WriteFile("go.mod", []byte("module example.org/check\n\ngo 1.27\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init"}, {"add", "go.mod"}, {"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}
