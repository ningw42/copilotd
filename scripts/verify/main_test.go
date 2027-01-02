package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Run the real tools on a tiny checkout, never on the enclosing test suite.
func checkout(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable in package build")
	}
	t.Chdir(t.TempDir())
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	write(t, "go.mod", "module example.org/check\n\ngo 1.27\n")
	for _, args := range [][]string{{"init"}, {"add", "go.mod"}, {"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestStaticReplay(t *testing.T) {
	checkout(t)
	const bad = "package check\n\nvar x=1\n"
	write(t, "check.go", bad)
	dir := filepath.Join(".scratch", "verify")
	for i := range 2 {
		if err := run([]string{"-static"}); err == nil || !strings.Contains(err.Error(), "format") {
			t.Fatalf("unformatted source: %v", err)
		}
		if read(t, "check.go") != bad || !strings.Contains(read(t, filepath.Join(dir, "format.log")), "check.go") {
			t.Fatal("missing diagnostic or rewritten source")
		}
		if i == 0 {
			write(t, filepath.Join(dir, "stale"), "old result")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "stale")); !os.IsNotExist(err) {
		t.Fatal("retained stale evidence")
	}
	write(t, "check.go", "package check\n\nvar x = 1\n")
	if err := run([]string{"-static"}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckFailures(t *testing.T) {
	checkout(t)
	for _, test := range []struct{ source, step string }{
		{"package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Printf(\"%d\", \"bad\") }\n", "vet"},
		{"package main\n", "build"},
		{"package main\n\nfunc main() {}\n", "tests"},
	} {
		write(t, "main.go", test.source)
		write(t, "main_test.go", "package main\n\nimport \"testing\"\n\nfunc TestFailure(t *testing.T) { t.Fatal(\"fixture failed\") }\n")
		if err := run(nil); err == nil || !strings.Contains(err.Error(), test.step+".log") {
			t.Fatalf("want failure in %s, got %v", test.step, err)
		}
		if !strings.Contains(read(t, ".scratch/verify/commands.json"), "\"exit\": 1") {
			t.Fatal("child status not retained")
		}
	}
	if !strings.Contains(read(t, ".scratch/verify/tests.log"), "fixture failed") {
		t.Fatal("missing live test diagnostic")
	}
}

func TestRejectFlagsBeforeVerification(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range []string{"-static -race", "-unknown", "-static extra"} {
		if err := run(strings.Fields(args)); err == nil {
			t.Errorf("accepted %s", args)
		}
		if _, err := os.Stat(".scratch"); !os.IsNotExist(err) {
			t.Fatalf("%s started verification", args)
		}
	}
}

func TestRaceRequiresCgoOutsideDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS race detector works without cgo")
	}
	checkout(t)
	t.Setenv("CGO_ENABLED", "0")
	write(t, "check.go", "package check\n")
	if err := run([]string{"-race"}); err == nil || !strings.Contains(err.Error(), "race") {
		t.Fatalf("unsupported race: %v", err)
	}
	if !strings.Contains(read(t, ".scratch/race-evidence/result.json"), "\"passed\": false") {
		t.Fatal("no evidence for failed prerequisite")
	}
}
