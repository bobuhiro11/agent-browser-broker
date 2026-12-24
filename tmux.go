package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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

const (
	browserPaneOption = "@agent-browser-broker-pane"
	displayPaneOption = "@agent-browser-broker-display"
)

func (t tmux) browserPane(name string) (string, error) {
	return t.run("show-options", "-qv", "-t", name, browserPaneOption)
}

func (t tmux) paneTTY(name string) (string, error) {
	pane, err := t.browserPane(name)
	if err != nil {
		return "", err
	}
	var out string
	if pane == "" {
		out, err = t.run("list-panes", "-t", "="+name, "-F", "#{pane_tty} #{pane_dead}")
	} else {
		out, err = t.run("display-message", "-p", "-t", pane, "#{pane_tty} #{pane_dead}")
	}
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
	if pane, err := t.displayPane(name); err == nil && pane != "" {
		if err := t.closeDisplay(name, pane); err != nil {
			return err
		}
	}
	if pane, err := t.browserPane(name); err == nil && tmuxPaneID.MatchString(pane) {
		if owner, err := t.run("display-message", "-p", "-t", pane, "#{session_name}"); err == nil && owner != "" && owner != name {
			if _, err := t.run("kill-pane", "-t", pane); err != nil {
				return err
			}
		}
	}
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
	return rows, pane, nil
}

// The tmux pipe forwards the original terminal bytes, including graphics
// passthrough. Closing either end of the display leaves the browser PTY intact.
const browserPipe = `exec 3>"$1/out" 4<"$1/in" 5<&0 || exit
cat <&5 >&3 &
output=$!
trap 'kill "$output" 2>/dev/null || :' EXIT
cat <&4`

const browserDisplay = `stty raw -echo || exit
tmux -S "$2" set-option -p -t "$TMUX_PANE" allow-passthrough on || exit
exec 3<"$1/out" 4>"$1/in" || exit
# The browser may have enabled these modes before its output was piped here.
for mode in $(tmux -S "$2" display-message -p -t "$3" \
	'#{?alternate_on,1049h,}
	#{?mouse_standard_flag,1000h,}
	#{?mouse_button_flag,1002h,}
	#{?mouse_any_flag,1003h,}
	#{?mouse_utf8_flag,1005h,}
	#{?mouse_sgr_flag,1006h,}
	#{?bracket_paste_flag,2004h,}
	#{?cursor_flag,,25l}'); do
	printf '\033[?%s' "$mode"
done
resize() {
	set -- "$1" "$2" $(stty size </dev/tty)
	[ "${3:-0}" -gt 0 ] && [ "${4:-0}" -gt 0 ] &&
		tmux -S "$1" resize-window -t "$2" -x "$4" -y "$3"
}
cat <&3 &
output=$!
cat </dev/tty >&4 &
input=$!
trap 'kill "$output" "$input" 2>/dev/null || :' EXIT
trap 'exit' HUP INT TERM
trap 'resize "$2" "$3"' WINCH
resize "$2" "$3"
# Request a fresh frame even when the window already has the requested size.
browser_pid=$(tmux -S "$2" display-message -p -t "$3" '#{pane_pid}')
[ -n "$browser_pid" ] && kill -WINCH "$browser_pid" 2>/dev/null
rm -f "$1/in" "$1/out"
rmdir "$1"
while kill -0 "$output" 2>/dev/null; do wait "$output"; done`

func (t tmux) displayPane(name string) (string, error) {
	pane, err := t.run("show-options", "-qv", "-t", name, displayPaneOption)
	if err != nil || pane == "" {
		return "", err
	}
	return t.run("display-message", "-p", "-t", pane, "#{?pane_dead,,#{pane_id}}")
}

func (t tmux) closeDisplay(name, pane string) error {
	_, err := t.run("kill-pane", "-t", pane)
	if err != nil {
		if current, lookupErr := t.displayPane(name); lookupErr != nil || current != "" {
			return err
		}
	}
	return nil
}

func (t tmux) refocusDisplay(name string) error {
	pane, err := t.displayPane(name)
	if err != nil || pane == "" {
		return err
	}
	_, err = t.run("select-pane", "-t", pane)
	return err
}

func (t tmux) focus(_, back, name string) error {
	pane, err := t.displayPane(name)
	if err != nil {
		return err
	}
	if pane != "" {
		_, err := t.run("select-pane", "-t", pane)
		return err
	}
	target := name + ":=browser"
	dir, err := os.MkdirTemp("", "broker-display-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, fifo := range []string{"in", "out"} {
		if err := syscall.Mkfifo(filepath.Join(dir, fifo), 0600); err != nil {
			return err
		}
	}
	pane, err = t.run("split-window", "-fhP", "-F", "#{pane_id}", "-t", back,
		"/bin/sh", "-c", browserDisplay, "sh", dir, t.socket, target)
	if err != nil {
		return err
	}
	pipe := "/bin/sh -c " + quoteShell(browserPipe) + " sh " + quoteShell(dir)
	if _, err := t.run("pipe-pane", "-IO", "-t", target, pipe); err != nil {
		t.closeDisplay(name, pane)
		return err
	}
	err = waitFor(context.Background(), 3*time.Second, func() bool {
		_, err := os.Stat(dir)
		return errors.Is(err, os.ErrNotExist)
	})
	if err == nil {
		_, err = t.run("set-option", "-t", name, displayPaneOption, pane,
			";", "select-pane", "-t", pane)
	}
	if err != nil {
		t.closeDisplay(name, pane)
		t.run("pipe-pane", "-t", target)
	}
	return err
}

func (t tmux) restore(client, back, name string) error {
	if pane, err := t.displayPane(name); err != nil {
		return err
	} else if pane != "" {
		return t.closeDisplay(name, pane)
	}
	// Presentations saved by older versions record the previous session ID.
	if strings.HasPrefix(back, "$") {
		_, err := t.run("switch-client", "-c", client, "-t", back)
		return err
	}
	pane, err := t.browserPane(name)
	if err != nil {
		return err
	}
	_, err = t.run("break-pane", "-d", "-s", pane, "-t", name+":", "-n", "browser")
	return err
}

func (t tmux) isVisible(name string) (bool, error) {
	if pane, err := t.displayPane(name); err != nil || pane != "" {
		return pane != "", err
	}
	pane, err := t.browserPane(name)
	if err != nil {
		return false, err
	}
	if pane == "" {
		pane = name + ":=browser"
	}
	out, err := t.run("display-message", "-p", "-t", pane, "#{session_name} #{session_attached}")
	if err != nil {
		return false, err
	}
	if out == "" {
		return false, errors.New("could not resolve the broker tmux pane")
	}
	return out != name+" 0", nil
}
