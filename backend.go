package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const tbVersion = "v0.19.0"

type backend struct {
	dist, name, root, run string
	tbSocket, agentDir    string
}

type browserView struct {
	Key       string
	PID       int
	TTY       string
	Port      int `json:"cdpPort"`
	Tabs      []tab
	OpenedTab int
}

type tab struct {
	ID     int
	Active bool
	Target string `json:"targetId"`
	URL    string
	Title  string
}

func resolveBackend(root, run string) (backend, error) {
	home, _ := os.UserHomeDir()
	launcher := os.Getenv("AGENT_BROWSER_BROKER_TERMINAL_BROWSER")
	if launcher == "" {
		// The curl installer puts an exec wrapper on PATH and ships the real
		// launcher in its data directory.
		data := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(data) {
			data = filepath.Join(home, ".local", "share")
		}
		launcher = filepath.Join(data, "terminal-browser", "app", "bin", "terminal-browser")
		if _, err := os.Stat(launcher); err != nil {
			launcher, _ = exec.LookPath("terminal-browser")
		}
	}
	path, err := filepath.EvalSymlinks(launcher)
	if launcher == "" || err != nil || !filepath.IsAbs(path) || filepath.Base(path) != "terminal-browser" ||
		filepath.Base(filepath.Dir(path)) != "bin" {
		return backend{}, errors.New("set AGENT_BROWSER_BROKER_TERMINAL_BROWSER to the packaged bin/terminal-browser executable")
	}
	dist := filepath.Dir(filepath.Dir(path))
	v, err := os.ReadFile(filepath.Join(dist, "VERSION"))
	if err != nil || strings.TrimSpace(string(v)) != tbVersion {
		return backend{}, errors.New("agent-browser-broker requires Terminal Browser " + tbVersion)
	}
	if f, err := os.Stat(filepath.Join(dist, "agent-browser", "bin", "agent-browser")); err != nil ||
		!f.Mode().IsRegular() || f.Mode().Perm()&0111 == 0 {
		return backend{}, errors.New("the Terminal Browser release is missing its bundled Agent Browser")
	}
	identity := regexp.MustCompile(`/Caskroom/terminal-browser/[^/]+`).ReplaceAllString(dist, "/Caskroom/terminal-browser/")
	name := "terminal-browser-" + digest(identity)
	return localBackend(dist, name, root, run), nil
}

var backendName = regexp.MustCompile(`^terminal-browser-[0-9a-f]{8}$`)

func localBackend(dist, name, root, run string) backend {
	return backend{dist, name, root, run, filepath.Join(run, name), filepath.Join(run, "agent")}
}

func (b backend) launcher() string     { return filepath.Join(b.dist, "bin", "terminal-browser") }
func (b backend) daemonSocket() string { return filepath.Join(b.tbSocket, "daemon.sock") }

func (b backend) setup() ([]string, error) {
	env := []string{
		"PIXEL_SKIP_GRAPHICS_CHECK=1",
		"TERMINAL_BROWSER_NO_TELEMETRY=1",
		"DO_NOT_TRACK=1",
		"XDG_RUNTIME_DIR=" + b.run,
	}
	// Preserve platform/enterprise networking and trust settings. Use an
	// allowlist so neither Electron nor Agent Browser inherits launch overrides.
	for _, key := range []string{"HOME", "USER", "LOGNAME", "PATH", "TERM", "LANG", "LC_ALL", "TMPDIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "DISPLAY", "WAYLAND_DISPLAY",
		"CODEX_SANDBOX", "CODEX_THREAD_ID", "CODEX_PERMISSION_PROFILE"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	for _, pair := range []struct{ key, name string }{
		{"TERMINAL_BROWSER_APPDATA", "profile"}, {"XDG_DATA_HOME", "data"}, {"XDG_CONFIG_HOME", "config"},
		{"XDG_STATE_HOME", "state"}, {"XDG_CACHE_HOME", "cache"},
	} {
		dir := filepath.Join(b.root, pair.name)
		if err := privateDir(dir); err != nil {
			return nil, err
		}
		env = append(env, pair.key+"="+dir)
	}
	for _, dir := range []string{b.tbSocket, b.agentDir, filepath.Join(b.root, "state", "terminal-browser")} {
		if err := privateDir(dir); err != nil {
			return nil, err
		}
	}
	// Skip Terminal Browser's unrelated first-run editor and skill installation.
	marker := filepath.Join(b.root, "state", "terminal-browser", "setup-version")
	if err := writePrivate(marker, []byte(tbVersion+" "+b.dist+"\n")); err != nil {
		return nil, err
	}
	return env, nil
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (b backend) profileReady() error {
	parent := filepath.Join(b.root, "profile")
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != b.name {
			return errors.New("unexpected profile under the broker directory; refusing to start another profile")
		}
	}
	path := filepath.Join(parent, b.name)
	if err := privateDir(path); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(path, "terminal-browser.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || parseErr != nil || pid <= 0 || pidAlive(pid) {
		return errors.New("the broker profile has a live or unverifiable owner")
	}
	return nil
}

func (b backend) ownsProfile(pid int) bool {
	file := filepath.Join(b.root, "profile", b.name, "terminal-browser.lock")
	raw, err := os.ReadFile(file)
	return err == nil && strings.TrimSpace(string(raw)) == strconv.Itoa(pid)
}

func socketJSON(path string, request any, reply any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return socketJSONContext(ctx, path, request, reply)
}

func socketJSONContext(ctx context.Context, path string, request, reply any) error {
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		c.SetDeadline(deadline)
	}
	if err := json.NewEncoder(c).Encode(request); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(c, 16<<20)).Decode(reply)
}

var browserKeyFormat = regexp.MustCompile(`^[1-9][0-9]*-[1-9][0-9]*$`)

func (b backend) view(key, cmd string, args map[string]any) (browserView, error) {
	var reply struct {
		ID   string
		OK   bool
		Data browserView
	}
	if !browserKeyFormat.MatchString(key) {
		return browserView{}, errors.New("invalid Terminal Browser instance key")
	}
	if args == nil {
		args = map[string]any{}
	}
	id := token()
	args["id"], args["cmd"] = id, cmd
	path := filepath.Join(b.tbSocket, "instances", key+".sock")
	if err := socketJSON(path, args, &reply, 12*time.Second); err != nil || !reply.OK ||
		reply.ID != id || reply.Data.Key != key ||
		!strings.HasPrefix(key, strconv.Itoa(reply.Data.PID)+"-") {
		return browserView{}, errors.New("Terminal Browser control request failed: " + cmd)
	}
	return reply.Data, nil
}

func (b backend) discover(tty string) (browserView, error) {
	path := filepath.Join(b.tbSocket, "instances")
	entries, err := os.ReadDir(path)
	if err != nil {
		return browserView{}, err
	}
	var found browserView
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".sock")
		if !ok {
			continue
		}
		row, err := b.view(key, "state", nil)
		if err != nil {
			continue
		}
		if found.Key != "" || row.TTY != tty {
			return browserView{}, errors.New("unexpected Terminal Browser instance in broker namespace")
		}
		found = row
	}
	if found.Key == "" {
		return browserView{}, errors.New("waiting for Terminal Browser")
	}
	return found, nil
}

func (b backend) daemonAlive() bool {
	c, err := net.DialTimeout("unix", b.daemonSocket(), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (b backend) requestShutdown() error {
	var reply struct{ OK bool }
	if err := socketJSON(b.daemonSocket(), map[string]string{"cmd": "shutdown"}, &reply, 5*time.Second); err != nil || !reply.OK {
		return errors.New("Terminal Browser did not acknowledge shutdown")
	}
	return nil
}

func (b backend) startAgent(s *session, endpoint string) error {
	if err := privateDir(b.agentDir); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(b.agentDir, s.Agent+".target"), map[string]any{
		"targetId": s.Target, "url": "", "pinned": true,
	}); err != nil {
		return err
	}
	path := filepath.Join(b.dist, "agent-browser", "bin", "agent-browser")
	version := exec.Command(path, "--version")
	version.Env = []string{"HOME=" + b.agentDir, "PATH=/usr/bin:/bin"}
	if out, err := version.Output(); err != nil || strings.TrimSpace(string(out)) != "agent-browser 0.38.1" {
		return errors.New("unsupported bundled Agent Browser version")
	}
	cmd := exec.Command(path)
	cmd.Dir = b.agentDir
	cmd.Env = []string{
		"HOME=" + b.agentDir, "PATH=/usr/bin:/bin", "AGENT_BROWSER_DAEMON=1",
		"AGENT_BROWSER_SESSION=" + s.Agent, "AGENT_BROWSER_SOCKET_DIR=" + b.agentDir,
		"AGENT_BROWSER_CDP=" + endpoint, "AGENT_BROWSER_PIN_TAB=1",
		"AGENT_BROWSER_IDLE_TIMEOUT_MS=600000",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return errors.New("could not start bundled Agent Browser")
	}
	go cmd.Wait()
	if err := waitFor(context.Background(), 5*time.Second, func() bool { return b.agentListening(s) }); err != nil {
		cmd.Process.Kill()
		return err
	}
	return nil
}

func (b backend) agentListening(s *session) bool {
	c, err := net.DialTimeout("unix", filepath.Join(b.agentDir, s.Agent+".sock"), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (b backend) agent(s *session, action string, args map[string]any, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	return b.agentContext(ctx, s, action, args, result)
}

func (b backend) agentContext(ctx context.Context, s *session, action string, args map[string]any, result any) error {
	if action != "close" {
		var binding struct {
			Target string `json:"targetId"`
			Pinned bool
		}
		f, err := privateFile(filepath.Join(b.agentDir, s.Agent+".target"), syscall.O_RDONLY)
		if err != nil {
			return errors.New("the Agent Browser tab binding is missing")
		}
		err = json.NewDecoder(io.LimitReader(f, 65536)).Decode(&binding)
		f.Close()
		if err != nil || !binding.Pinned || binding.Target != s.Target {
			return errors.New("the Agent Browser tab binding no longer matches the assigned target")
		}
	}
	var reply struct {
		ID      string
		Success bool
		Data    json.RawMessage
	}
	if args == nil {
		args = map[string]any{}
	}
	id := token()
	args["id"], args["action"] = id, action
	path := filepath.Join(b.agentDir, s.Agent+".sock")
	if err := socketJSONContext(ctx, path, args, &reply); err != nil || reply.ID != id || !reply.Success {
		return fmt.Errorf("Agent Browser %s failed; an action already sent may have taken effect", action)
	}
	if result != nil && json.Unmarshal(reply.Data, result) != nil {
		return errors.New("invalid Agent Browser response")
	}
	return nil
}

func (b backend) stopAgent(s *session) error {
	if s.Agent == "" {
		return nil
	}
	if b.agentListening(s) {
		if err := b.agent(s, "close", nil, nil); err != nil {
			return err
		}
		if err := waitFor(context.Background(), 5*time.Second, func() bool { return !b.agentListening(s) }); err != nil {
			return err
		}
	}
	for _, suffix := range []string{".target", ".engine", ".extensions"} {
		if err := os.Remove(filepath.Join(b.agentDir, s.Agent+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
