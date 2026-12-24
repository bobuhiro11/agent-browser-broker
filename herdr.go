package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type herdr struct{ socket, caller string }

type herdrTab struct {
	ID        string `json:"tab_id"`
	Workspace string `json:"workspace_id"`
	Label     string
	Focused   bool
	PaneCount int `json:"pane_count"`
}

type herdrPane struct {
	ID        string `json:"pane_id"`
	Workspace string `json:"workspace_id"`
	Tab       string `json:"tab_id"`
	Focused   bool
}

var errHerdrTabMissing = errors.New("broker tab is missing in Herdr")

func (h herdr) call(method string, params map[string]any, out any) error {
	info, err := os.Lstat(h.socket)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("Herdr requires a local socket owned by the current user")
	}
	id := token()
	var reply struct {
		ID     string
		Result json.RawMessage
		Error  json.RawMessage
	}
	msg := map[string]any{"id": id, "method": method, "params": params}
	if err := socketJSON(h.socket, msg, &reply, 5*time.Second); err != nil || reply.ID != id ||
		len(reply.Error) != 0 || len(reply.Result) == 0 {
		return fmt.Errorf("Herdr %s failed", method)
	}
	if out != nil && json.Unmarshal(reply.Result, out) != nil {
		return fmt.Errorf("invalid Herdr %s response", method)
	}
	return nil
}

func (h herdr) pane(id string) (herdrPane, error) {
	var reply struct{ Pane herdrPane }
	if !herdrPaneID.MatchString(id) {
		return herdrPane{}, errors.New("show requires a caller pane inside Herdr")
	}
	err := h.call("pane.get", map[string]any{"pane_id": id}, &reply)
	if err != nil {
		return herdrPane{}, err
	}
	if !herdrPaneID.MatchString(reply.Pane.ID) || !herdrTabID.MatchString(reply.Pane.Tab) ||
		reply.Pane.Workspace != strings.SplitN(reply.Pane.Tab, ":", 2)[0] {
		return herdrPane{}, errors.New("invalid Herdr pane identity")
	}
	return reply.Pane, nil
}

func (h herdr) tab(label string) (herdrTab, error) {
	var reply struct{ Tabs []herdrTab }
	if err := h.call("tab.list", map[string]any{}, &reply); err != nil {
		return herdrTab{}, err
	}
	var found herdrTab
	for _, row := range reply.Tabs {
		if row.Label != label {
			continue
		}
		if found.ID != "" || !herdrTabID.MatchString(row.ID) || row.PaneCount != 1 {
			return herdrTab{}, errors.New("expected a unique single-pane broker tab in Herdr")
		}
		found = row
	}
	if found.ID == "" {
		return herdrTab{}, errHerdrTabMissing
	}
	return found, nil
}

func (h herdr) tabPane(t herdrTab) (herdrPane, error) {
	var reply struct{ Panes []herdrPane }
	if err := h.call("pane.list", map[string]any{"workspace_id": t.Workspace}, &reply); err != nil {
		return herdrPane{}, err
	}
	var found herdrPane
	for _, p := range reply.Panes {
		if p.Tab != t.ID {
			continue
		}
		if found.ID != "" || !herdrPaneID.MatchString(p.ID) {
			return herdrPane{}, errors.New("expected a single browser pane in Herdr")
		}
		found = p
	}
	if found.ID == "" {
		return herdrPane{}, errors.New("the browser pane is missing in Herdr")
	}
	return found, nil
}

func (h herdr) start(label, launcher string, env []string) error {
	p, err := h.pane(h.caller)
	if err != nil {
		return err
	}
	var created struct {
		Tab  herdrTab
		Root herdrPane `json:"root_pane"`
	}
	paneEnv := []string{"TERM", "HERDR_ENV", "HERDR_PANE_ID", "HERDR_TAB_ID",
		"HERDR_WORKSPACE_ID", "HERDR_SOCKET_PATH", "HERDR_BIN_PATH"}
	const prefix = "AGENT_BROWSER_BROKER_LAUNCH_"
	values := make(map[string]string)
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if key != "TERM" {
			// Login shells may reset PATH or profile variables during startup.
			source := prefix + key
			paneEnv = append(paneEnv, key+"="+source)
			values[source] = value
		}
	}
	// Terminal Browser v0.19.0 normally edits Herdr's config during its
	// graphics check. Use a private compatibility file for that check.
	run := values[prefix+"XDG_RUNTIME_DIR"]
	if !filepath.IsAbs(run) {
		return errors.New("missing private runtime directory for Herdr launch")
	}
	config := filepath.Join(run, "herdr-graphics.toml")
	if err := writePrivate(config, []byte("[experimental]\nkitty_graphics = true\n")); err != nil {
		return err
	}
	paneEnv = append(paneEnv, "HERDR_CONFIG_PATH="+prefix+"HERDR_CONFIG_PATH")
	values[prefix+"HERDR_CONFIG_PATH"] = config
	// Supply environment values when spawning the pane. The typed command
	// expands names so proxy credentials never enter terminal output or history.
	if err := h.call("tab.create", map[string]any{
		"workspace_id": p.Workspace, "focus": false, "label": label, "env": values,
	}, &created); err != nil {
		return err
	}
	if !herdrPaneID.MatchString(created.Root.ID) || !herdrTabID.MatchString(created.Tab.ID) ||
		created.Root.Tab != created.Tab.ID || created.Tab.Workspace != p.Workspace ||
		created.Tab.Focused || created.Tab.Label != label || created.Tab.PaneCount != 1 {
		return errors.New("Herdr did not create the expected background browser tab")
	}
	command := launchCommand(launcher, nil, paneEnv...)
	return h.call("pane.send_input", map[string]any{"pane_id": created.Root.ID, "text": command, "keys": []string{"Enter"}}, nil)
}

func (h herdr) paneTTY(label string) (string, error) {
	t, err := h.tab(label)
	if err != nil {
		return "", err
	}
	p, err := h.tabPane(t)
	if err != nil {
		return "", err
	}
	var reply struct {
		Info struct {
			ID  string `json:"pane_id"`
			PID int    `json:"shell_pid"`
			TTY string
		} `json:"process_info"`
	}
	if err := h.call("pane.process_info", map[string]any{"pane_id": p.ID}, &reply); err != nil {
		return "", err
	}
	if reply.Info.ID != p.ID || reply.Info.PID <= 0 {
		return "", errors.New("Herdr could not identify the browser pane process")
	}
	tty := reply.Info.TTY
	if tty == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "tty=", "-p", strconv.Itoa(reply.Info.PID)).Output()
		if err != nil {
			return "", errors.New("could not identify the Herdr browser pane TTY")
		}
		tty = strings.TrimSpace(string(out))
	}
	if strings.ContainsAny(tty, "? \r\n\t") || tty == "" || tty == "-" {
		return "", errors.New("could not identify the Herdr browser pane TTY")
	}
	if !strings.HasPrefix(tty, "/dev/") {
		// BSD ps abbreviates a macOS tty as sNNN.
		if strings.HasPrefix(tty, "s") && !strings.Contains(tty, "/") {
			tty = "tty" + tty
		}
		tty = "/dev/" + tty
	}
	return tty, nil
}

func (h herdr) destroy(label string) error {
	t, err := h.tab(label)
	if errors.Is(err, errHerdrTabMissing) || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = h.call("tab.close", map[string]any{"tab_id": t.ID}, nil)
	if err != nil {
		// The pane can exit and take its tab with it after the lookup.
		if _, lookupErr := h.tab(label); errors.Is(lookupErr, errHerdrTabMissing) {
			return nil
		}
	}
	return err
}

func (h herdr) locateClient(caller string) (string, string, error) {
	p, err := h.pane(caller)
	return "", p.ID, err
}

func (h herdr) focus(_, _, target string) error {
	return h.focusPane(target)
}

func (h herdr) restore(_, back, _ string) error {
	return h.focusPane(back)
}

func (h herdr) focusPane(target string) error {
	id := target
	if !herdrPaneID.MatchString(id) {
		t, err := h.tab(target)
		if err != nil {
			return err
		}
		p, err := h.tabPane(t)
		if err != nil {
			return err
		}
		id = p.ID
	}
	var reply struct{ Pane herdrPane }
	err := h.call("pane.focus", map[string]any{"pane_id": id}, &reply)
	if err != nil {
		return err
	}
	if reply.Pane.ID != id || !reply.Pane.Focused {
		return errors.New("Herdr did not focus the requested pane")
	}
	return nil
}

func (h herdr) isVisible(label string) (bool, error) {
	t, err := h.tab(label)
	return t.Focused, err
}
