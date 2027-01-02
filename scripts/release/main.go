// Command release rehearses packaging. It never creates tags or publishes.
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ningw42/copilotd/scripts/internal/replay"
)

const output = ".scratch/release"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	version := flags.String("version", "dev", "version to embed and use in archive names")
	checksums := flags.Bool("checksums", false, "validate existing archives and write checksums.txt")
	all := flags.Bool("all", false, "build all targets and write checksums.txt")
	var target string
	flags.Func("target", "build one of "+strings.Join(replay.Targets, ", "), func(value string) error {
		if target != "" || !slices.Contains(replay.Targets, value) {
			return fmt.Errorf("invalid or repeated target: %q", value)
		}
		target = value
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	// The same unquoted value must be safe in a path, Go linker flags,
	// and a replay command in both PowerShell and POSIX shells.
	if !regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._+-]*$").MatchString(*version) {
		return fmt.Errorf("unsafe version: %q", *version)
	}
	var mode string
	switch {
	case *all && !*checksums && target == "":
		mode = "-all"
	case *checksums && !*all && target == "":
		mode = "-checksums"
	case target != "" && !*all && !*checksums:
		mode = "-target " + target
	default:
		return errors.New("require exactly one of -all, -target or -checksums")
	}
	// Invalidate the previous result before any fallible assembly step.
	if err := remove(filepath.Join(output, "checksums.txt")); err != nil {
		return err
	}
	source, err := replay.HEAD()
	if err != nil {
		return err
	}
	selected := replay.Targets
	if target != "" {
		selected = []string{target}
	}
	source.Print("go run ./scripts/release "+mode+" -version "+*version, strings.Join(selected, ","), output)
	if *checksums {
		return checksumsFor(output, *version)
	}
	if err := os.MkdirAll(".scratch", 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(".scratch", "release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if target != "" {
		if err := os.MkdirAll(output, 0700); err != nil {
			return err
		}
		platform := describeTarget(target)
		name := platform.archiveName(*version)
		if err := remove(filepath.Join(output, name)); err != nil {
			return err
		}
		if err := platform.build(stage, *version, source); err != nil {
			return err
		}
		return os.Rename(filepath.Join(stage, name), filepath.Join(output, name))
	}
	for _, item := range replay.Targets {
		if err := describeTarget(item).build(stage, *version, source); err != nil {
			return err
		}
	}
	if err := checksumsFor(stage, *version); err != nil {
		return err
	}
	if err := os.RemoveAll(output); err != nil {
		return err
	}
	return os.Rename(stage, output)
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

type releaseTarget struct {
	goos, arch            string
	executable, extension string
}

func describeTarget(target string) releaseTarget {
	goos, arch, _ := strings.Cut(target, "/")
	if goos == "windows" {
		return releaseTarget{goos, arch, "copilotd.exe", ".zip"}
	}
	return releaseTarget{goos, arch, "copilotd", ".tar.gz"}
}

func (t releaseTarget) archiveName(version string) string {
	return "copilotd_" + version + "_" + t.goos + "_" + t.arch + t.extension
}

func (t releaseTarget) build(dir, version string, source replay.Source) error {
	target := t.goos + "/" + t.arch
	binary := filepath.Join(dir, t.executable)
	const inject = " -X github.com/ningw42/copilotd/internal/build."
	flags := "-s -w" + inject + "Version=" + version + inject + "Commit=" + source.Commit[:7] + inject + "Date=" + source.Date
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", flags, "-o", binary, "./cmd/copilotd")
	cmd.Env = append(os.Environ(), "GOFLAGS= ", "GOOS="+t.goos, "GOARCH="+t.arch, "CGO_ENABLED=0")
	cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
	fmt.Println("Building", target)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build %s: %w", target, err)
	}
	file, err := os.Open(binary)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, t.archiveName(version))
	archive, err := os.Create(path)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(t.pack(archive, file, version), archive.Close(), file.Close(), os.Remove(binary)); err != nil {
		return fmt.Errorf("archive %s: %w", target, err)
	}
	return nil
}

// A standard archive comment distinguishes a renamed stale release without
// adding another member or executing the cross-compiled binary.
func (t releaseTarget) pack(dst io.Writer, src *os.File, version string) error {
	if t.extension == ".zip" {
		z := zip.NewWriter(dst)
		if err := z.SetComment(version); err != nil {
			return err
		}
		entry, err := z.Create(t.executable)
		if err == nil {
			_, err = io.Copy(entry, src)
		}
		return errors.Join(err, z.Close())
	}
	stat, err := src.Stat()
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(dst)
	gz.Comment = version
	tr := tar.NewWriter(gz)
	err = tr.WriteHeader(&tar.Header{Name: t.executable, Mode: 0755, Size: stat.Size()})
	if err == nil {
		_, err = io.Copy(tr, src)
	}
	return errors.Join(err, tr.Close(), gz.Close())
}
