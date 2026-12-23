package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var (
	errBusy       = errors.New("another operation is in progress; retry when it completes")
	errWaitingURL = errors.New("waiting for URL")
)

func (br broker) activity(flags int) (*os.File, error) {
	f, err := lockFile(filepath.Join(br.root, "activity.lock"), flags|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("browser is busy: %w", errBusy)
	}
	return f, err
}

// Browser I/O can be slow. Keep the session lock and an activity lock while
// releasing the metadata lock, then reload metadata written by other sessions.
func (br broker) browserIO(s *state, flags int, fn func() error) error {
	f, err := br.activity(flags)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := flock(br.lock, syscall.LOCK_UN); err != nil {
		return err
	}
	opErr := fn()
	if err := flock(br.lock, syscall.LOCK_EX); err != nil {
		return err
	}
	updated, err := readState(br.root)
	if err != nil {
		return err
	}
	// The caller still holds this session's lock, so keep its in-memory
	// objects. Other sessions may have changed their state or ref counters.
	if x := s.Sessions[br.id]; x != nil {
		updated.Sessions[br.id] = x
	}
	if parked := s.Parked[br.id]; parked != nil {
		if updated.Parked == nil {
			updated.Parked = map[string]map[int]*session{}
		}
		updated.Parked[br.id] = parked
	}
	*s = *updated
	return opErr
}

func (br broker) probe(s *state, x *session, ws string) (observation, error) {
	var o observation
	selector := ""
	if x.Auth != nil {
		selector = x.Auth.SuccessSelector
	}
	err := br.browserIO(s, syscall.LOCK_SH, func() error {
		var err error
		o, err = inspectPageWithSelector(ws, selector)
		return err
	})
	return o, err
}

func (br broker) open(ctx context.Context, s *state, x *session, t tab, destination string, timeout time.Duration) error {
	ws, err := pageWS(s.Endpoint, t)
	if err != nil {
		return err
	}
	before, err := br.probe(s, x, ws)
	if err != nil {
		return err
	}
	u, _ := webURL(destination)
	x.Origin, x.Refs, x.ResumeNavigation = origin(u), nil, false
	x.AppPath, x.AppDocument = pathFingerprint(u), 0
	if previous, err := webURL(before.URL); err == nil && origin(previous) == x.Origin && pathFingerprint(previous) == x.AppPath {
		x.AppDocument = before.Document
	}
	if err := br.save(s); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	var newDocument bool
	err = br.browserIO(s, syscall.LOCK_SH, func() error {
		var err error
		newDocument, err = navigateDocument(ws, destination, timeout)
		return err
	})
	if err != nil {
		return err
	}
	for {
		current, err := br.probe(s, x, ws)
		if err == nil && (!newDocument || current.Document != before.Document) {
			if err := br.poll(s, x, t, current); err != nil {
				return err
			}
			if current.Loaded {
				br.output.result(map[string]any{"url": safePageURL(current.URL), "title": printable(current.Title)})
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("navigation was sent but the page is still loading; inspect the tab before retrying")
		}
		if err := br.browserIO(s, syscall.LOCK_SH, func() error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
				return nil
			}
		}); err != nil {
			if errors.Is(err, errBusy) {
				return errors.New("navigation was sent; inspect the tab before retrying")
			}
			return err
		}
	}
}
