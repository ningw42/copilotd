package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ningw42/copilotd/scripts/internal/replay"
)

func checksumsFor(dir, version string) error {
	byName := make(map[string]string)
	var names []string
	for _, target := range replay.Targets {
		name := archiveName(target, version)
		byName[name] = target
		names = append(names, name)
	}
	slices.Sort(names)
	fmt.Printf("Required archives in %s: %s\n", output, strings.Join(names, ", "))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || byName[entry.Name()] == "" {
			return fmt.Errorf("unexpected release entry %s", entry.Name())
		}
	}
	var manifest strings.Builder
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := validate(path, byName[name], version); err != nil {
			return fmt.Errorf("validate %s: %w", name, err)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		if err := errors.Join(copyErr, f.Close()); err != nil {
			return err
		}
		fmt.Fprintf(&manifest, "%x  %s\n", h.Sum(nil), name)
	}
	// Do not expose a partial manifest, even if writing or closing fails.
	f, err := os.CreateTemp(dir, "manifest-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := io.WriteString(f, manifest.String())
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	fmt.Print(manifest.String())
	return os.Rename(f.Name(), filepath.Join(dir, "checksums.txt"))
}

// Never execute downloaded or cross-compiled binaries. Check the single
// root entry, archive integrity and embedded build target before publication.
func validate(path, target, version string) error {
	if strings.HasSuffix(path, ".zip") {
		z, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer z.Close()
		if z.Comment != version {
			return fmt.Errorf("archive version mismatch: want %s", version)
		}
		if len(z.File) != 1 || z.File[0].Name != "copilotd.exe" || !z.File[0].Mode().IsRegular() {
			return errors.New("expected only copilotd.exe")
		}
		f, err := z.File[0].Open()
		if err != nil {
			return err
		}
		return errors.Join(checkBinary(target, f), f.Close())
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if gz.Comment != version {
		return fmt.Errorf("archive version mismatch: want %s", version)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil {
		return err
	}
	if h.Name != "copilotd" || h.Typeflag != tar.TypeReg || h.Mode&0111 == 0 {
		return errors.New("expected executable copilotd")
	}
	if err := checkBinary(target, tr); err != nil {
		return err
	}
	if _, err := tr.Next(); err != io.EOF {
		return fmt.Errorf("expected end of tar after copilotd, got %v", err)
	}
	// Read through the gzip trailer to verify the CRC.
	if n, err := io.Copy(io.Discard, gz); err != nil || n != 0 {
		return fmt.Errorf("invalid gzip trailer (%d extra bytes): %v", n, err)
	}
	return nil
}

func checkBinary(target string, r io.Reader) error {
	f, err := os.CreateTemp("", "copilotd-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	info, err := buildinfo.Read(f)
	if err != nil {
		return err
	}
	values := map[string]string{}
	for _, s := range info.Settings {
		values[s.Key] = s.Value
	}
	if info.Path != "github.com/ningw42/copilotd/cmd/copilotd" || values["CGO_ENABLED"] != "0" || values["-trimpath"] != "true" || values["GOOS"]+"/"+values["GOARCH"] != target {
		return errors.New("executable metadata does not match release target")
	}
	return nil
}
