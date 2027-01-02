package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/scripts/internal/testrepo"
)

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
	index := filepath.Join(t.TempDir(), "caller-index")
	t.Setenv("GIT_INDEX_FILE", index)
	testrepo.Checkout(t)
	if _, err := os.Stat(index); !os.IsNotExist(err) {
		t.Fatal("checkout wrote caller's Git index")
	}
	const bad = "package check\n\nvar x=1\n"
	write(t, "check.go", bad)
	dir := filepath.Join(".scratch", "verify")
	for i := range 2 {
		if err := run([]string{"-static"}, io.Discard); err == nil || !strings.Contains(err.Error(), "format") {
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
	if err := run([]string{"-static"}, os.Stderr); err != nil {
		t.Fatal(err)
	}
}

func TestCheckFailures(t *testing.T) {
	testrepo.Checkout(t)
	t.Setenv("GOFLAGS", "-run=^$")
	for _, test := range []struct{ source, step string }{
		{"package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Printf(\"%d\", \"bad\") }\n", "vet"},
		{"package main\n", "build"},
		{"package main\n\nfunc main() {}\n", "tests"},
	} {
		write(t, "main.go", test.source)
		write(t, "main_test.go", "package main\n\nimport \"testing\"\n\nfunc TestFailure(t *testing.T) { t.Fatal(\"fixture failed\") }\n")
		// Keep expected diagnostics out of the outer go test -json stream:
		// GitHub would annotate a successful job with the fixture vet error.
		var diagnostics bytes.Buffer
		if err := run(nil, &diagnostics); err == nil || !strings.Contains(err.Error(), test.step+".log") {
			t.Fatalf("want failure in %s, got %v", test.step, err)
		}
		if test.step == "vet" && !strings.Contains(diagnostics.String(), "fmt.Printf") {
			t.Fatalf("missing live vet diagnostic: %s", diagnostics.String())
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
	for _, args := range []string{
		"-static -race", "-unknown", "-static extra", "-native -race", "-native -static",
		"-native-ci", "-native -runner local", "-native -target=", "-native -native-ci -target linux/amd64",
		"-native -target linux/amd64 -runner ubuntu-24.04",
		"-native-ci=false", "-static -native-ci=false", "-race -native-ci=false", "-native -native-ci=false",
	} {
		if err := run(strings.Fields(args), io.Discard); err == nil {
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
	testrepo.Checkout(t)
	t.Setenv("CGO_ENABLED", "0")
	write(t, "check.go", "package check\n")
	if err := run([]string{"-race"}, io.Discard); err == nil || !strings.Contains(err.Error(), "race") {
		t.Fatalf("unsupported race: %v", err)
	}
	if !strings.Contains(read(t, ".scratch/race-evidence/result.json"), "\"passed\": false") {
		t.Fatal("no evidence for failed prerequisite")
	}
}

func TestHostedNativeRequiresMatchingDisposableRunner(t *testing.T) {
	testrepo.Checkout(t)
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "self-hosted")
	for _, tc := range []struct{ target, want string }{
		{"plan9/386", "not requested native"},
		{runtime.GOOS + "/" + runtime.GOARCH, "disposable"},
	} {
		err := run([]string{"-native", "-native-ci", "-target", tc.target, "-runner", "ubuntu-24.04"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("target %s: %v", tc.target, err)
		}
		result := read(t, ".scratch/native-usage/verification/result.json")
		if !strings.Contains(result, "go run ./scripts/verify -native\"") || strings.Contains(result, "go run ./scripts/verify -native -native-ci") {
			t.Fatalf("unsafe replay: %s", result)
		}
	}
}
