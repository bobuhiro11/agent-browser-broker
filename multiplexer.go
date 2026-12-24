package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type multiplexer interface {
	paneTTY(string) (string, error)
	start(string, string, []string) error
	destroy(string) error
	locateClient(string) (client, back string, err error)
	focus(client, back, target string) error
	restore(client, back, target string) error
	isVisible(string) (bool, error)
}

type muxCaller struct{ kind, socket, pane string }

var (
	tmuxPaneID  = regexp.MustCompile(`^%[0-9]+$`)
	herdrPaneID = regexp.MustCompile(`^w[0-9]+:p[0-9]+$`)
	herdrTabID  = regexp.MustCompile(`^w[0-9]+:t[0-9]+$`)
)

func currentMux() muxCaller {
	if pane := os.Getenv("HERDR_PANE_ID"); herdrPaneID.MatchString(pane) {
		return muxCaller{"herdr", os.Getenv("HERDR_SOCKET_PATH"), pane}
	}
	socket, _, ok := strings.Cut(os.Getenv("TMUX"), ",")
	if pane := os.Getenv("TMUX_PANE"); ok && tmuxPaneID.MatchString(pane) {
		return muxCaller{"tmux", socket, pane}
	}
	return muxCaller{}
}

func (c muxCaller) sessionID() string {
	switch c.kind {
	case "tmux":
		return "pane-" + c.pane[1:]
	case "herdr":
		return "herdr-" + strings.ReplaceAll(c.pane, ":", "-")
	}
	return ""
}

func (c muxCaller) bind(s *state) (multiplexer, error) {
	if s.MuxKind == "" {
		if c.kind == "" || !filepath.IsAbs(c.socket) {
			return nil, errors.New("run agent-browser-broker in a local Herdr or tmux pane")
		}
		s.MuxKind, s.MuxSocket = c.kind, c.socket
	} else if c.kind != "" && (c.kind != s.MuxKind || c.socket != s.MuxSocket) {
		return nil, errors.New("another Herdr or tmux server owns this browser; use that server")
	}
	if !filepath.IsAbs(s.MuxSocket) {
		return nil, errors.New("invalid multiplexer socket path")
	}
	switch s.MuxKind {
	case "tmux":
		return tmux{s.MuxSocket}, nil
	case "herdr":
		return herdr{socket: s.MuxSocket, caller: c.pane}, nil
	default:
		return nil, errors.New("unknown multiplexer in broker state")
	}
}

func launchCommand(launcher string, env []string, paneEnv ...string) string {
	args := []string{"exec", "/usr/bin/env", "-i"}
	for _, item := range paneEnv {
		key, source, renamed := strings.Cut(item, "=")
		if !renamed {
			source = key
		}
		args = append(args, `"`+key+`=$`+source+`"`)
	}
	for _, item := range env {
		if !strings.HasPrefix(item, "TERM=") {
			args = append(args, quoteShell(item))
		}
	}
	args = append(args, quoteShell(launcher), "open", "about:blank")
	return strings.Join(args, " ")
}
