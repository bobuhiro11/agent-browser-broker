package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"syscall"
	"time"
)

func (br broker) screenshot(ctx context.Context, s *state, x *session, t tab, ws string, before observation, args []string) error {
	path := "screenshot-" + token() + ".png"
	if len(args) != 0 {
		path = args[0]
	}
	destination, err := artifactDestination(path)
	if err != nil {
		return err
	}

	// Capture directly on the assigned page socket. Keep the PNG in memory
	// until the broker confirms that there was no intervening navigation or sign-in.
	var reply struct{ Data []byte }
	captureCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := br.browserIO(s, syscall.LOCK_SH, func() error {
		return cdpRequestContext(captureCtx, ws, "Page.captureScreenshot", map[string]any{
			"format": "png", "fromSurface": true,
		}, &reply, 64<<20)
	}); err != nil {
		return err
	}
	after, err := br.probe(s, x, ws)
	if err != nil {
		return err
	}
	if err := br.poll(s, x, t, after); err != nil {
		return err
	}
	if after.Document != before.Document || after.URL != before.URL {
		return errors.New("page changed during screenshot; inspect the tab and try again")
	}
	if _, err := png.DecodeConfig(bytes.NewReader(reply.Data)); err != nil {
		return errors.New("Terminal Browser did not produce a valid PNG")
	}
	if err := br.browserIO(s, syscall.LOCK_SH, func() error {
		return publishArtifact(ctx, destination, bytes.NewReader(reply.Data))
	}); err != nil {
		return err
	}
	br.output.result(map[string]any{"path": path})
	if !br.output.json {
		fmt.Fprintln(br.out, printable(path))
	}
	return nil
}
