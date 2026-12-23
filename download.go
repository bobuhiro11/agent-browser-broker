package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

type frameTree struct {
	Frame       struct{ ID string }
	ChildFrames []frameTree
}

func (f frameTree) contains(id string) bool {
	if id != "" && f.Frame.ID == id {
		return true
	}
	for _, child := range f.ChildFrames {
		if child.contains(id) {
			return true
		}
	}
	return false
}

var downloadID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,80}$`)
var downloadStage = regexp.MustCompile(`^\.download-[0-9]+$`)
var errDownloadReset = errors.New("could not restore Terminal Browser download behavior")

func (br broker) removeDownloadStage(s *state) error {
	if s.DownloadStaging == "" {
		return nil
	}
	if !downloadStage.MatchString(s.DownloadStaging) {
		return errors.New("invalid broker download staging record")
	}
	return os.RemoveAll(filepath.Join(br.root, s.DownloadStaging))
}

func (br broker) recoverDownload(s *state) error {
	if s.DownloadStaging == "" {
		return nil
	}
	if !downloadStage.MatchString(s.DownloadStaging) {
		return errors.New("invalid broker download staging record")
	}
	if err := br.browserIO(s, syscall.LOCK_EX, func() error {
		if err := resetDownloads(s.Endpoint); err != nil {
			return err
		}
		return br.removeDownloadStage(s)
	}); err != nil {
		return err
	}
	s.DownloadStaging = ""
	return br.save(s)
}

func resetDownloads(browserWS string) error {
	var ignored map[string]any
	if err := cdpRequest(browserWS, "Browser.setDownloadBehavior", map[string]string{"behavior": "default"}, &ignored); err != nil {
		return errDownloadReset
	}
	return nil
}

func (br broker) download(ctx context.Context, s *state, x *session, t tab, ws string, o observation, r request) error {
	path := r.downloadPath
	if r.cmd == "download" {
		path = r.args[1]
	}
	if path == "" {
		path = "download-" + token()
	}
	destination, err := artifactDestination(path)
	if err != nil {
		return err
	}

	var selector string
	if r.cmd == "download" {
		selector, err = br.selector(s, x, o, r.args[0])
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(br.root, ".download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	// Record staging before changing the shared browser. Clear the record
	// only after restoring download routing and removing the directory.
	s.DownloadStaging = filepath.Base(staging)
	if err := br.save(s); err != nil {
		return err
	}

	wsBrowser := s.Endpoint
	var src *os.File
	var resetFailed, clickSent bool
	err = br.browserIO(s, syscall.LOCK_EX, func() error {
		transferCtx, cancel := context.WithTimeout(ctx, r.timeout)
		defer cancel()
		var start func(context.Context) error
		if selector != "" {
			start = func(ctx context.Context) error {
				return br.b.agentContext(ctx, x, "click", map[string]any{"selector": selector}, nil)
			}
		}
		guid, started, err := downloadFromTab(transferCtx, wsBrowser, ws, staging, start)
		clickSent, resetFailed = started, errors.Is(err, errDownloadReset)
		if err != nil {
			return err
		}
		src, err = os.Open(filepath.Join(staging, guid))
		if err != nil {
			src = nil
			return errors.New("completed download was not staged by Terminal Browser")
		}
		if info, err := src.Stat(); err != nil || !info.Mode().IsRegular() {
			return errors.New("Terminal Browser did not stage a regular file")
		}
		return nil
	})
	if src != nil {
		defer src.Close()
	}
	if !resetFailed {
		// On macOS and Linux the opened file remains readable after unlink.
		// No other session can recover this record while we hold the state lock.
		if cleanupErr := os.RemoveAll(staging); cleanupErr == nil {
			s.DownloadStaging = ""
			err = errors.Join(err, br.save(s))
		} else {
			err = errors.Join(err, cleanupErr)
		}
	}
	if err != nil {
		if clickSent {
			return fmt.Errorf("download action may have taken effect; inspect the tab before retrying: %w", err)
		}
		return err
	}
	got, err := br.probe(s, x, ws)
	if err != nil {
		return fmt.Errorf("download completed but could not be saved; inspect the tab before retrying: %w", err)
	}
	if err := br.poll(s, x, t, got); err != nil {
		return err
	}

	err = br.browserIO(s, syscall.LOCK_SH, func() error {
		return publishArtifact(ctx, destination, src)
	})
	if err != nil {
		return fmt.Errorf("download completed but could not be saved; inspect the tab before retrying: %w", err)
	}
	br.output.result(map[string]string{"path": destination})
	if !br.output.json {
		fmt.Fprintln(br.out, printable(destination))
	}
	return nil
}

type downloadEvent struct {
	ID     int
	Error  json.RawMessage
	Method string
	Params struct{ FrameID, GUID, State string }
}

func downloadFromTab(ctx context.Context, browserWS, pageWS, staging string, start func(context.Context) error) (guid string, clickSent bool, opErr error) {
	var reply struct{ FrameTree frameTree }
	if err := cdpRequestContext(ctx, pageWS, "Page.getFrameTree", map[string]any{}, &reply, 2<<20); err != nil {
		return "", false, err
	}

	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	c, response, err := dialer.DialContext(ctx, browserWS, nil)
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		return "", false, errors.New("could not connect to local CDP for download")
	}
	transferCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer c.Close()
	stop := context.AfterFunc(transferCtx, func() { c.Close() })
	defer stop()
	c.SetReadLimit(2 << 20)

	// Browser download behavior is context-wide. Cancel only incomplete
	// transfers attributed to this tab before restoring the default behavior.
	var pending = map[string]bool{}
	defer func() {
		cancel()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cleanupCancel()
		var ignored map[string]any
		for id := range pending {
			if err := cdpRequestContext(cleanupCtx, browserWS, "Browser.cancelDownload", map[string]string{"guid": id}, &ignored, 2<<20); err != nil {
				opErr = errors.Join(opErr, errors.New("could not confirm cancellation of the selected download"))
			}
		}
		// Give the reset its own deadline even if cancellation was unresponsive.
		opErr = errors.Join(opErr, resetDownloads(browserWS))
	}()
	if err := c.WriteJSON(map[string]any{
		"id": 1, "method": "Browser.setDownloadBehavior",
		"params": map[string]any{"behavior": "allowAndName", "downloadPath": staging, "eventsEnabled": true},
	}); err != nil {
		return "", false, errors.New("could not configure local download")
	}
	// An event may precede the acknowledgement, including when a page starts
	// a delayed download while the command is setting up the listener.
	var early []downloadEvent
	for {
		var e downloadEvent
		if err := c.ReadJSON(&e); err != nil {
			return "", false, errors.New("could not configure local download")
		}
		if e.ID == 1 {
			if len(e.Error) != 0 {
				return "", false, errors.New("Terminal Browser rejected download configuration")
			}
			break
		}
		if e.Method == "Browser.downloadWillBegin" || e.Method == "Browser.downloadProgress" {
			early = append(early, e)
		}
	}
	events := make(chan downloadEvent)
	go func() {
		defer close(events)
		send := func(e downloadEvent) bool {
			select {
			case events <- e:
				return true
			case <-transferCtx.Done():
				return false
			}
		}
		for _, e := range early {
			if !send(e) {
				return
			}
		}
		for {
			var e downloadEvent
			if c.ReadJSON(&e) != nil || !send(e) {
				return
			}
		}
	}()
	var click <-chan error
	if start != nil {
		done := make(chan error, 1)
		clickSent = true
		click = done
		go func() { done <- start(transferCtx) }()
	}
	var selected string
	complete := false
	for !complete || click != nil {
		select {
		case err := <-click:
			if err != nil {
				return "", clickSent, err
			}
			click = nil
		case e, ok := <-events:
			if !ok {
				if err := transferCtx.Err(); err != nil {
					return "", clickSent, err
				}
				return "", clickSent, errors.New("download did not complete; check the tab before retrying")
			}
			switch e.Method {
			case "Browser.downloadWillBegin":
				if !reply.FrameTree.contains(e.Params.FrameID) || !downloadID.MatchString(e.Params.GUID) {
					continue
				}
				pending[e.Params.GUID] = true
				if selected != "" && selected != e.Params.GUID {
					return "", clickSent, errors.New("more than one download started in the selected tab")
				}
				selected = e.Params.GUID
			case "Browser.downloadProgress":
				if selected == "" || e.Params.GUID != selected {
					continue
				}
				switch e.Params.State {
				case "completed":
					delete(pending, selected)
					complete = true
				case "canceled":
					delete(pending, selected)
					return "", clickSent, errors.New("download was canceled")
				}
			}
		case <-transferCtx.Done():
			return "", clickSent, transferCtx.Err()
		}
	}
	return selected, clickSent, nil
}
