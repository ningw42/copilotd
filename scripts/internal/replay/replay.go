// Package replay identifies a checkout and prints shell-independent local commands.
package replay

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

const Host = runtime.GOOS + "/" + runtime.GOARCH

// Targets lists the platforms supported for native acceptance and releases.
var Targets = []string{"darwin/arm64", "linux/amd64", "windows/amd64", "windows/arm64"}

type Source struct {
	Commit, Date string
}

func HEAD() (Source, error) {
	out, err := exec.Command("git", "log", "-1", "--format=%H%n%cI", "HEAD").Output()
	if err != nil {
		return Source{}, fmt.Errorf("read Git HEAD: %w", err)
	}
	commit, date, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !ok || len(commit) < 7 || date == "" {
		return Source{}, fmt.Errorf("invalid Git revision: %q", out)
	}
	return Source{strings.TrimSpace(commit), date}, nil
}

func (s Source) Print(command, target, dir string) {
	fmt.Printf("revision: %s  Go: %s  host: %s  target: %s  output: %s\nLocal replay:\n%s\n", s.Commit, runtime.Version(), Host, target, dir, command)
}
