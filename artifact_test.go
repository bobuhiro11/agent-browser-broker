package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type artifactReader func([]byte) (int, error)

func (r artifactReader) Read(p []byte) (int, error) { return r(p) }

func TestPublishArtifactOnlyRevealsCompleteFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	wantErr := errors.New("transfer interrupted")
	reader := artifactReader(func(p []byte) (int, error) {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination exposed during copy: %v", err)
		}
		return copy(p, "partial"), wantErr
	})
	if err := publishArtifact(context.Background(), path, reader); !errors.Is(err, wantErr) {
		t.Fatalf("write error: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("failed copy left artifacts: %v (%v)", entries, err)
	}

	reader = func(p []byte) (int, error) {
		if err := os.WriteFile(path, []byte("racing writer"), 0600); err != nil {
			t.Fatal(err)
		}
		return copy(p, "new contents"), io.EOF
	}
	if err := publishArtifact(context.Background(), path, reader); !errors.Is(err, errArtifactExists) {
		t.Fatalf("destination collision: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "racing writer" {
		t.Fatalf("destination was replaced: %q (%v)", raw, err)
	}

	path = filepath.Join(dir, "complete")
	if err := publishArtifact(context.Background(), path, strings.NewReader("full file")); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil || string(raw) != "full file" {
		t.Fatalf("incomplete file: %q (%v)", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file was not owner-only: %v", err)
	}
}

func TestArtifactDestinationRejectsSymlinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	if _, err := artifactDestination(path); !errors.Is(err, errArtifactExists) {
		t.Fatalf("symlink destination: %v", err)
	}
}
