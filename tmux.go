package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

type tmux struct{ socket string }

func (t tmux) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", append([]string{"-S", t.socket}, args...)...).Output()
	if err != nil {
		return "", errors.New("tmux " + args[0] + " failed")
	}
	return strings.TrimSpace(string(out)), nil
}

func (t tmux) paneTTY(name string) (string, error) {
	out, err := t.run("list-panes", "-t", "="+name, "-F", "#{pane_tty} #{pane_dead}")
	tty, ok := strings.CutSuffix(out, " 0")
	if err != nil || !ok || strings.ContainsAny(tty, " \n\t") || !strings.HasPrefix(tty, "/dev/") {
		return "", errors.New("the broker tmux session has no single live browser pane")
	}
	return tty, nil
}

func quoteShell(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }

func (t tmux) start(name, launcher string, env []string) error {
	if _, err := t.run("new-session", "-d", "-s", name, "-n", "browser", "-x", "120", "-y", "40",
		"/bin/sleep 60"); err != nil {
		return err
	}
	target := name + ":browser"
	if _, err := t.run("set-option", "-p", "-t", target, "allow-passthrough", "on"); err != nil {
		return err
	}
	// Use the pane's TMUX variables, with the broker's controlled launch environment.
	command := launchCommand(launcher, env, "TMUX", "TMUX_PANE", "TERM")
	_, err := t.run("respawn-pane", "-k", "-t", target, command)
	return err
}

func (t tmux) destroy(name string) error {
	_, err := t.run("kill-session", "-t", "="+name)
	if err == nil {
		return nil
	}
	if _, statErr := os.Stat(t.socket); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	if sessions, listErr := t.run("list-sessions", "-F", "#{session_name}"); listErr == nil {
		for _, session := range strings.Split(sessions, "\n") {
			if session == name {
				return err
			}
		}
		return nil
	}
	return err
}

func (t tmux) locateClient(pane string) (string, string, error) {
	if !tmuxPaneID.MatchString(pane) {
		return "", "", errors.New("show requires a caller pane inside tmux")
	}
	sid, err := t.run("display-message", "-p", "-t", pane, "#{session_id}")
	if err != nil || !strings.HasPrefix(sid, "$") {
		return "", "", errors.New("could not resolve caller tmux session")
	}
	rows, err := t.run("list-clients", "-t", sid, "-F", "#{client_tty}")
	if err != nil || !strings.HasPrefix(rows, "/dev/") || strings.Contains(rows, "\n") {
		return "", "", errors.New("show requires exactly one attached client in the caller's tmux session")
	}
	return rows, sid, nil
}

func (t tmux) focus(client, target string) error {
	_, err := t.run("switch-client", "-c", client, "-t", target)
	return err
}

func (t tmux) isVisible(name string) (bool, error) {
	out, err := t.run("display-message", "-p", "-t", name+":browser", "#{session_attached}")
	if err != nil {
		return false, err
	}
	return out != "0", nil
}
