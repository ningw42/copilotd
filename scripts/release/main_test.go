package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/scripts/internal/testrepo"
)

func TestRejectInvalidReleaseBeforeAssembly(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range []string{"", "-version v1", "-all -checksums", "-all -target linux/amd64", "-target plan9/386", "-target= -all", "-target linux/amd64 -checksums", "-checksums extra", "-unknown"} {
		if err := run(strings.Fields(args)); err == nil || strings.Contains(err.Error(), "Git HEAD") {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, value := range []string{"", "../dev", "a\\b", "x y", "v\t", "v\x01", "v\n", "v;x", "v$input"} {
		if err := run([]string{"-all", "-version", value}); err == nil || !strings.Contains(err.Error(), "version") {
			t.Errorf("version %q: %v", value, err)
		}
	}
	if _, err := os.Stat(".scratch"); !os.IsNotExist(err) {
		t.Fatal("invalid input started assembly")
	}
}

func releaseFixture(t *testing.T) {
	t.Helper()
	testrepo.Checkout(t)
	if err := os.MkdirAll("cmd/copilotd", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("cmd/copilotd/main.go", []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTargetAndFailedRebuild(t *testing.T) {
	releaseFixture(t)
	args := []string{"-target", "linux/amd64"}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(output, "copilotd_dev_linux_amd64.tar.gz")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil || h.Name != "copilotd" || h.Mode&0111 == 0 || h.Size == 0 {
		t.Fatalf("bad archive: %v %v", h, err)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatal("extra file or malformed archive")
	}
	gz.Close()
	f.Close()
	if err := os.Remove("cmd/copilotd/main.go"); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(output, "copilotd_dev_windows_arm64.zip")
	for _, name := range []string{sibling, filepath.Join(output, "checksums.txt")} {
		if err := os.WriteFile(name, []byte("previous"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(args); err == nil {
		t.Fatal("missing source succeeded")
	}
	for _, name := range []string{path, filepath.Join(output, "checksums.txt")} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("stale %s", name)
		}
	}
	if b, err := os.ReadFile(sibling); err != nil || string(b) != "previous" {
		t.Fatalf("lost sibling: %v", err)
	}
}

func TestRehearsalAndManifestOnly(t *testing.T) {
	releaseFixture(t)
	const version = "v0.0.0-local"
	if err := run([]string{"-all", "-version", version}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove("cmd/copilotd/main.go"); err != nil {
		t.Fatal(err)
	} // No rebuild can succeed.
	var want strings.Builder
	for _, suffix := range []string{"darwin_arm64.tar.gz", "linux_amd64.tar.gz", "windows_amd64.zip", "windows_arm64.zip"} {
		name := "copilotd_v0.0.0-local_" + suffix
		b, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&want, "%x  %s\n", sha256.Sum256(b), name)
	}
	manifest := filepath.Join(output, "checksums.txt")
	args := []string{"-checksums", "-version", version}
	for i := range 2 {
		if i == 1 {
			if err := os.Remove(manifest); err != nil {
				t.Fatal(err)
			}
			if err := run(args); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(manifest)
		if err != nil || string(got) != want.String() {
			t.Fatalf("bad checksums: %s, %v", got, err)
		}
	}
	first := filepath.Join(output, "copilotd_v0.0.0-local_windows_arm64.zip")
	for _, tc := range []string{"duplicate.zip", "copilotd_dev_windows_arm64.zip", "missing", "corrupt"} {
		if err := os.WriteFile(manifest, []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(output, tc)
		switch tc {
		case "missing":
			if err := os.Remove(first); err != nil {
				t.Fatal(err)
			}
		case "corrupt":
			if err := os.WriteFile(first, []byte("not zip"), 0600); err != nil {
				t.Fatal(err)
			}
		default:
			b, err := os.ReadFile(first)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(other, b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := run(args); err == nil {
			t.Fatalf("accepted %s", tc)
		}
		if _, err := os.Stat(manifest); !os.IsNotExist(err) {
			t.Fatalf("%s left old manifest", tc)
		}
		if tc != "missing" && tc != "corrupt" {
			if err := os.Remove(other); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestManifestRejectsRenamedStaleRelease(t *testing.T) {
	releaseFixture(t)
	if err := run([]string{"-all", "-version", "v1"}); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(output + "/copilotd_v1_*")
	if err != nil || len(names) != 4 {
		t.Fatalf("archives: %v %v", names, err)
	}
	for _, name := range names {
		if err := os.Rename(name, strings.Replace(name, "_v1_", "_v2_", 1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"-checksums", "-version", "v2"}); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("renamed release: %v", err)
	}
}
