package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var errArtifactExists = errors.New("destination already exists")

func artifactDestination(path string) (string, error) {
	destination, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(destination); err == nil {
		return "", errArtifactExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return destination, nil
}

type cancellableReader struct {
	ctx context.Context
	src io.Reader
}

func (r cancellableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// A destination only becomes visible once the complete file is available.
// Linking on the destination filesystem also prevents replacing a file that
// another process creates between the initial destination check and publication.
func publishArtifact(ctx context.Context, destination string, src io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stage, err := os.CreateTemp(filepath.Dir(destination), ".agent-browser-broker-*")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, err = io.Copy(stage, cancellableReader{ctx, src})
	if err == nil {
		err = stage.Sync()
	}
	if err := errors.Join(err, stage.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Link(stage.Name(), destination); errors.Is(err, os.ErrExist) {
		return errArtifactExists
	} else {
		return err
	}
}
