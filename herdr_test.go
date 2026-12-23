package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMultiplexerSelectionAndOwnership(t *testing.T) {
	t.Setenv("TMUX", "/tmp/mux-test,1,0")
	t.Setenv("TMUX_PANE", "%42")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/herdr-test")
	t.Setenv("HERDR_PANE_ID", "w2:p3")
	c := currentMux()
	s := &state{}
	m, err := c.bind(s)
	if _, ok := m.(herdr); err != nil || !ok || c.sessionID() != "herdr-w2-p3" {
		t.Fatalf("expected Herdr caller and adapter, got %+v and %T (%v)", c, m, err)
	}
	t.Setenv("HERDR_PANE_ID", "")
	c = currentMux()
	if c.sessionID() != "pane-42" {
		t.Fatal(c)
	}
	if _, err := c.bind(s); err == nil {
		t.Fatal("replaced an existing Herdr owner with tmux")
	}
	m, err = c.bind(&state{})
	if _, ok := m.(tmux); err != nil || !ok {
		t.Fatalf("expected tmux adapter, got %T (%v)", m, err)
	}
}

func TestHerdrIntegration(t *testing.T) {
	bin, launcher := os.Getenv("AGENT_BROWSER_BROKER_HERDR_INTEGRATION"), os.Getenv("AGENT_BROWSER_BROKER_INTEGRATION")
	if bin == "" || launcher == "" {
		t.Skip("set the Herdr and Terminal Browser integration executable paths")
	}
	home := t.TempDir()
	socket := filepath.Join(home, "h.sock")
	config := filepath.Join(home, "herdr.toml")
	const settings = "[terminal]\nkitty_graphics = true\n"
	if err := os.WriteFile(config, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("HERDR_SOCKET_PATH", socket)
	t.Setenv("HERDR_CONFIG_PATH", config)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "herdr-state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "herdr-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "herdr-cache"))
	t.Setenv("AGENT_BROWSER_BROKER_TERMINAL_BROWSER", launcher)
	t.Setenv("AGENT_BROWSER_BROKER_SESSION", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, bin, "server")
	var serverLog bytes.Buffer
	server.Stderr = &serverLog
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { server.Process.Kill(); server.Wait() }()
	h := herdr{socket: socket}
	if err := waitFor(ctx, 7*time.Second, func() bool {
		return h.call("tab.list", map[string]any{}, nil) == nil
	}); err != nil {
		t.Fatal(err)
	}

	var created struct {
		P herdrPane `json:"root_pane"`
	}
	if err := h.call("workspace.create", map[string]any{"cwd": home, "focus": true}, &created); err != nil {
		t.Fatal(err)
	}
	caller := created.P.ID
	t.Setenv("HERDR_PANE_ID", caller)
	storage := func() (string, string, error) { return storageDirs(home) }
	root, runtimeDir, err := storage()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtimeDir)
	defer func() {
		if err := run(context.Background(), []string{"shutdown"}, io.Discard, io.Discard, storage); err != nil {
			t.Error(err)
		}
	}()
	testCall := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(ctx, args, &out, io.Discard, storage)
		return out.String(), err
	}
	ok := func(args ...string) string {
		t.Helper()
		out, err := testCall(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}

	var humanFinished atomic.Bool
	var submissions atomic.Int32
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			fmt.Fprint(w, `<!doctype html><h1>Herdr browser</h1><a href="/file">Download</a><form method="post" action="/submit"><button>Submit</button></form><script>localStorage.herdr="shared"</script>`)
		case "/submit":
			if r.Method != http.MethodPost {
				t.Error("unexpected navigation to the form handler")
			}
			submissions.Add(1)
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		case "/file":
			w.Header().Set("Content-Disposition", `attachment; filename="herdr.txt"`)
			fmt.Fprint(w, "Herdr file")
		case "/shared":
			fmt.Fprint(w, `<!doctype html><p id="data"></p><script>document.querySelector('#data').textContent='Herdr '+localStorage.herdr</script>`)
		case "/login":
			fmt.Fprint(w, `<!doctype html><input autocomplete="one-time-code"><script>
			setInterval(async () => { if ((await fetch('/human')).status === 204) location.href='/page' }, 200)
			</script>`)
		case "/human":
			if humanFinished.Load() {
				w.WriteHeader(204)
			} else {
				w.WriteHeader(202)
			}
		}
	}))
	defer sim.Close()
	ok("open", sim.URL+"/page")
	if got, err := os.ReadFile(config); err != nil || string(got) != settings {
		t.Fatal("launch changed the user's Herdr configuration")
	}
	if got := ok("snapshot"); !strings.Contains(got, "Herdr browser") {
		t.Fatal(got)
	}
	var label string
	if err := locked(root, func(s *state) error { label = s.MuxTarget; return nil }); err != nil {
		t.Fatal(err)
	}
	visible := func(want bool) bool { got, err := h.isVisible(label); return err == nil && got == want }
	if !visible(false) {
		t.Fatal("opening the browser stole focus")
	}
	image := filepath.Join(home, "herdr.png")
	ok("screenshot", image)
	capture, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(capture)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "herdr.txt")
	ok("download", "a", file)
	if data, err := os.ReadFile(file); err != nil || string(data) != "Herdr file" {
		t.Fatalf("Herdr download: %q (%v)", data, err)
	}
	if !visible(false) {
		t.Fatal("saving artifacts stole focus")
	}
	ok("show")
	if !visible(true) {
		t.Fatal("show did not focus the browser")
	}
	ok("hide")
	if !visible(false) {
		t.Fatal("hide did not return focus")
	}
	p, err := h.pane(caller)
	if err != nil || !p.Focused {
		t.Fatalf("caller pane is not focused: %v", err)
	}

	var second struct {
		P herdrPane `json:"root_pane"`
	}
	if err := h.call("tab.create", map[string]any{"workspace_id": created.P.Workspace, "focus": false}, &second); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", second.P.ID)
	ok("open", sim.URL+"/shared")
	if got := ok("snapshot"); !strings.Contains(got, "Herdr shared") {
		t.Fatal(got)
	}
	firstID := (muxCaller{kind: "herdr", pane: caller}).sessionID()
	secondID := (muxCaller{kind: "herdr", pane: second.P.ID}).sessionID()
	if got := ok("sessions"); !strings.Contains(got, firstID) || !strings.Contains(got, secondID) {
		t.Fatal(got)
	}
	t.Setenv("HERDR_PANE_ID", caller)

	result := make(chan error, 1)
	watchCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	go func() { result <- run(watchCtx, []string{"click", "button"}, io.Discard, io.Discard, storage) }()
	if err := waitFor(watchCtx, 8*time.Second, func() bool { return visible(true) }); err != nil {
		stop()
		t.Fatalf("authentication did not focus the browser: %v", <-result)
	}
	humanFinished.Store(true)
	if err := <-result; !errors.Is(err, errHuman) {
		t.Fatalf("automatic completion: %v", err)
	}
	if !visible(false) {
		t.Fatal("browser did not hide after authentication")
	}
	if got := ok("snapshot"); !strings.Contains(got, "Herdr browser") {
		t.Fatal(got)
	}
	if got := submissions.Load(); got != 1 {
		t.Fatalf("form was submitted %d times", got)
	}
	ok("shutdown")
	if _, err := h.tab(label); !errors.Is(err, errHerdrTabMissing) {
		t.Fatalf("browser tab survived shutdown: %v", err)
	}
	if p, err := h.pane(caller); err != nil || !p.Focused {
		t.Fatalf("the caller pane was affected by shutdown: %v", err)
	}
}
