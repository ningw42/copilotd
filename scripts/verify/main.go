// Command verify runs the same checks locally and in CI from the module root.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ningw42/copilotd/scripts/internal/replay"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "verify:", err)
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	static := flags.Bool("static", false, "check formatting, vet and build only")
	race := flags.Bool("race", false, "run the uncached race suite with JSON evidence")
	native := flags.Bool("native", false, "verify local cgo-disabled executable and run native suite")
	ci := flags.Bool("native-ci", false, "enable hosted-only checks on a disposable GitHub runner")
	target := flags.String("target", "", "hosted native GOOS/GOARCH")
	runner := flags.String("runner", "", "hosted runner label")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	command := "go run ./scripts/verify"
	folder := "verify"
	if (*static && *race) || (*native && (*static || *race)) {
		return errors.New("select only one verification mode")
	}
	if *static {
		command += " -static"
	}
	if *race {
		command += " -race"
		folder = "race-evidence"
	}
	if *ci {
		if !*native || *target == "" || *runner == "" {
			return errors.New("-native-ci requires -native, -target and -runner together")
		}
	} else {
		hostedOption := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "native-ci" || f.Name == "target" || f.Name == "runner" {
				hostedOption = true
			}
		})
		if hostedOption {
			return errors.New("hosted options require -native -native-ci -target and -runner together")
		}
		*target, *runner = replay.Host, "local"
	}
	if *native {
		command += " -native"
		folder = "native-usage"
	}
	// The hosted runner owns sibling host preparation and restoration logs.
	if *ci {
		folder = filepath.Join(folder, "verification")
	}
	dir, err := filepath.Abs(filepath.Join(".scratch", folder))
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	source, err := replay.HEAD()
	if err != nil {
		return err
	}
	source.Print(command, *target, dir)
	// An empty GOFLAGS falls back to go env -w. Whitespace means no flags,
	// so user test filters cannot silently turn a full suite into a pass.
	v := verification{dir: dir, stderr: stderr, env: append(os.Environ(), "GOFLAGS= ")}
	if *native {
		err = v.native(*target, *runner, *ci)
	} else {
		err = v.check(source, *static, *race)
	}
	result := map[string]any{"command": command, "target": *target, "runner": *runner, "native_ci": *ci, "revision": source.Commit, "passed": err == nil, "error": fmt.Sprint(err)}
	return errors.Join(err, v.json("result.json", result))
}

func (v *verification) check(source replay.Source, static, race bool) error {
	if err := os.WriteFile(filepath.Join(v.dir, "source-sha.txt"), []byte(source.Commit+"\n"), 0600); err != nil {
		return err
	}
	if err := v.execute("go-version.txt", "go", "version"); err != nil {
		return err
	}
	if err := v.execute("go-environment.json", "go", "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOOS", "GOARCH", "CGO_ENABLED"); err != nil {
		return err
	}
	if race {
		return v.race()
	}
	if err := v.static(); err != nil {
		return err
	}
	if static {
		return nil
	}
	return v.execute("tests.log", "go", "test", "./...", "-count=1")
}

func (v *verification) static() error {
	// Do not traverse .git, scratch evidence or the vendored module cache.
	entries, err := os.ReadDir(".")
	if err != nil {
		return err
	}
	args := []string{"gofmt", "-l"}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".") && name != "vendor" && (entry.IsDir() || strings.HasSuffix(name, ".go")) {
			args = append(args, "./"+name)
		}
	}
	out, err := v.capture("format.log", args...)
	if err != nil {
		return err
	}
	if out != "" {
		return errors.New("format: gofmt reported unformatted files (see format.log)")
	}
	if err := v.execute("vet.log", "go", "vet", "./..."); err != nil {
		return err
	}
	return v.execute("build.log", "go", "build", "./...")
}

func (v *verification) race() error {
	data, err := os.ReadFile(filepath.Join(v.dir, "go-environment.json"))
	if err != nil {
		return err
	}
	var env map[string]string
	if err := json.Unmarshal(data, &env); err != nil {
		return err
	}
	if replay.Host == "windows/arm64" {
		return errors.New("race detector unsupported on windows/arm64")
	}
	if runtime.GOOS != "darwin" && env["CGO_ENABLED"] != "1" {
		return fmt.Errorf("race detector on %s requires CGO_ENABLED=1 and a C compiler", replay.Host)
	}
	// The Go toolchain checks remaining platform and compiler requirements.
	err = v.execute("tests.json", "go", "test", "-race", "-json", "./...", "-count=1")
	last := v.commands[len(v.commands)-1]
	if last.Output != "tests.json" {
		return err
	}
	status := fmt.Sprintf("%s\nexit=%d\n", strings.Join(last.Argv, " "), last.Exit)
	return errors.Join(err, os.WriteFile(filepath.Join(v.dir, "command-status.txt"), []byte(status), 0600))
}
