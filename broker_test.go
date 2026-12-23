package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommandsRejectPassthrough(t *testing.T) {
	for _, argv := range [][]string{
		{"open", "--cdp", "9222"}, {"open", "file:///etc/passwd"},
		{"open", "https://user:secret@example.org/"}, {"snapshot", "--profile=/tmp/p"},
		{"click", "--cdp"}, {"fill", "@e1", "--state=/tmp/state"}, {"show", "--browser=another"},
	} {
		if _, err := parse(argv); err == nil {
			t.Errorf("accepted %q", argv)
		}
	}
	if _, err := parse([]string{"fill", "@e2", "apostrophe ' and spaces"}); err != nil {
		t.Fatal(err)
	}
}

func TestAuthSignalsAndReturn(t *testing.T) {
	const app = "https://app.example.org"
	rules := []authRule{{Host: "*.identity.example.org", PathPrefix: "/login", Group: "company", ReturnOrigin: app, SuccessPathPrefix: "/dashboard", SuccessSelector: "#application"}}
	for _, tc := range []struct {
		url       string
		challenge bool
		captcha   bool
		want      string
	}{
		{"https://accounts.google.com/signin", false, false, "accounts.google.com"},
		{"https://tenant.okta.com/app/id", false, false, "tenant.okta.com"},
		{"https://login.microsoftonline.com/acme/oauth2/v2.0/authorize", false, false, "login.microsoftonline.com/acme"},
		{"https://github.com/login/device", false, false, "github.com"},
		{"https://github.com/blog", false, false, ""},
		{"https://github.com.evil.example/login", false, false, ""},
		{"https://custom.example/sso?client_id=abc&redirect_uri=https%3A%2F%2Fapp.example.org", false, false, "custom.example"},
		{"https://tenant.identity.example.org/login/start", false, false, "company"},
		{"https://tenant.identity.example.org.evil.example/login/start", false, false, ""},
		{app + "/web-login", true, false, "app.example.org"},
		{app + "/verification", false, true, "app.example.org"},
	} {
		got := detectAuth(observation{URL: tc.url, Challenge: tc.challenge, Captcha: tc.captcha}, app, rules)
		if (got == nil && tc.want != "") || (got != nil && got.Group != tc.want) {
			t.Errorf("%s: got %+v, want %s", tc.url, got, tc.want)
		}
	}
	w := detectAuth(observation{URL: "https://tenant.identity.example.org/login/start"}, app, rules)
	now := time.Now()
	for _, o := range []observation{
		{URL: app + "/", Ready: true},
		{URL: app + "/dashboard", Ready: true, Challenge: true},
		{URL: "https://elsewhere.example/dashboard", Ready: true},
	} {
		if returned(w, o, rules, now) {
			t.Fatalf("accepted ambiguous return: %+v", o)
		}
	}
	if returned(w, observation{URL: app + "/dashboard", Ready: true, Success: true, Status: 403}, rules, now) ||
		returned(w, observation{URL: app + "/dashboard", Ready: true, Document: 100}, rules, now) {
		t.Fatal("access denied or a missing success marker must not confirm authentication")
	}
	o := observation{URL: app + "/dashboard", Ready: true, Success: true, Document: 123}
	if returned(w, o, rules, now) || !returned(w, o, rules, now.Add(time.Second)) {
		t.Fatal("expected a stable return to a configured landing page")
	}
	unconfigured := detectAuth(observation{URL: app + "/login", Challenge: true}, app, nil)
	denied := observation{URL: app + "/access-denied", Ready: true, Document: 124}
	if returned(unconfigured, denied, nil, now) || returned(unconfigured, denied, nil, now.Add(time.Second)) {
		t.Fatal("an unconfigured landing page must not confirm authentication")
	}
	w.Manual = true
	if returned(w, o, rules, now.Add(2*time.Second)) {
		t.Fatal("manual handoff auto-resumed")
	}
}

func TestDefaultAuthReturn(t *testing.T) {
	const app = "https://app.example.org"
	appURL, err := webURL(app + "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	x := &session{Origin: app, AppPath: pathFingerprint(appURL), AppDocument: 10}
	challenge := observation{URL: "https://tenant.okta.com/login", Document: 20}
	w := detectAuth(challenge, x.Origin, nil)
	w.setDefaultReturn(x, challenge)
	if !w.canAutoReturn() {
		t.Fatal("known application route did not enable automatic return")
	}

	now := time.Now()
	valid := observation{URL: appURL.String(), Loaded: true, Ready: true, Status: 200, Document: 30}
	for name, change := range map[string]func(*observation){
		"unexpected path":    func(o *observation) { o.URL = app + "/access-denied" },
		"unexpected origin":  func(o *observation) { o.URL = "https://other.example/workspace" },
		"denied":             func(o *observation) { o.Status = 403 },
		"unavailable status": func(o *observation) { o.Status = 0 },
		"loading":            func(o *observation) { o.Loaded = false },
		"visible challenge":  func(o *observation) { o.Challenge = true },
		"cached application": func(o *observation) { o.Document = 10 },
		"challenge document": func(o *observation) { o.Document = 20 },
		"OAuth callback":     func(o *observation) { o.URL += "?code=opaque" },
		"fragment error":     func(o *observation) { o.URL += "#error=access_denied" },
	} {
		t.Run(name, func(t *testing.T) {
			wait, observed := *w, valid
			change(&observed)
			if returned(&wait, observed, nil, now) || returned(&wait, observed, nil, now.Add(time.Second)) {
				t.Fatal("ambiguous page released the handoff")
			}
		})
	}
	if returned(w, valid, nil, now) || !returned(w, valid, nil, now.Add(time.Second)) {
		t.Fatal("expected automatic return after the application page stabilized")
	}
	samePath := observation{URL: valid.URL, Challenge: true, Document: 40}
	w = detectAuth(samePath, x.Origin, nil)
	w.setDefaultReturn(x, samePath)
	if w.canAutoReturn() {
		t.Fatal("same-path sign-in needs an explicit completion rule")
	}
}

func TestFederatedSignInWithoutProviderRules(t *testing.T) {
	const app = "https://app.example.org"
	for _, tc := range []struct {
		name, url, expected string
		samlPost, relay     bool
		status              int
		want                bool
	}{
		{name: "same-origin OIDC", url: app + "/identity/authorize?client_id=work&response_type=code&scope=openid", expected: app, want: true},
		{name: "custom domain OAuth", url: "https://login.example.org/authorize?client_id=work&redirect_uri=https%3A%2F%2Fapp.example.org", expected: app, want: true},
		{name: "pushed authorization request", url: app + "/identity/authorize?client_id=work&request_uri=urn%3Aexample%3Arequest", want: true},
		{name: "JWT authorization request", url: app + "/identity/authorize?client_id=work&request=opaque", want: true},
		{name: "SAML Redirect binding", url: app + "/identity/sso?SAMLRequest=opaque", expected: app, want: true},
		{name: "SAML POST continuation", url: app + "/identity/sso", expected: app, samlPost: true, want: true},
		{name: "SAML assertion relay", url: app + "/identity/callback", expected: app, relay: true},
		{name: "SAML assertion query", url: app + "/identity/callback?SAMLResponse=opaque", expected: app},
		{name: "SAML administration", url: "https://login.example.org/saml/settings", expected: app},
		{name: "authorization callback", url: "https://login.example.org/result?client_id=work&code=opaque&redirect_uri=app", expected: app},
		{name: "silent authorize", url: app + "/identity/authorize?client_id=work&response_type=code&prompt=none", expected: app},
		{name: "known silent authorize", url: "https://login.microsoftonline.com/acme/oauth2/v2.0/authorize?client_id=work&response_type=code&prompt=none", expected: app},
		{name: "unrelated response type", url: app + "/report?client_id=work&response_type=json", expected: app},
		{name: "HTTP status alone", url: app + "/access", expected: app, status: 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := observation{URL: tc.url, SAMLRequest: tc.samlPost, AuthRelay: tc.relay, Status: tc.status}
			if got := detectAuth(o, tc.expected, nil); (got != nil) != tc.want {
				t.Fatalf("auth detected = %v, want %v", got != nil, tc.want)
			}
		})
	}
}

func TestConfiguredReturnWaitsForProtocolRelay(t *testing.T) {
	const app = "https://app.example.org"
	now := time.Now()
	for _, o := range []observation{
		{URL: app + "/dashboard", AuthRelay: true},
		{URL: app + "/dashboard?SAMLResponse=opaque"},
		{URL: app + "/dashboard?error=access_denied"},
		{URL: app + "/dashboard#error=access_denied"},
	} {
		w := &authWait{ReturnTo: app, SuccessPath: "/dashboard", SuccessSelector: "#app"}
		o.Ready, o.Success, o.Document, o.Status = true, true, 100, 200
		if returned(w, o, nil, now) || returned(w, o, nil, now.Add(time.Second)) {
			t.Fatal("intermediate or failed callback released the session")
		}
	}
}

func TestLockedStateSerializesUpdates(t *testing.T) {
	dir := t.TempDir()
	var group sync.WaitGroup
	for i := 0; i < 12; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := locked(dir, func(s *state) error {
				s.NextRef++
				return writeJSON(filepath.Join(dir, "state.json"), s)
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if err := locked(dir, func(s *state) error {
		if s.NextRef != 12 {
			return fmt.Errorf("lost updates: %d", s.NextRef)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProfileAndStatePermissions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "private")
	if err := privateDir(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := privateDir(path); err == nil {
		t.Fatal("accepted public directory")
	}
	link := filepath.Join(root, "lock")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := locked(root, func(*state) error { return nil }); err == nil {
		t.Fatal("followed a symlink")
	}
}

func TestTerminalBrowserIntegration(t *testing.T) {
	launcher := os.Getenv("AGENT_BROWSER_BROKER_INTEGRATION")
	if launcher == "" {
		t.Skip("set AGENT_BROWSER_BROKER_INTEGRATION to the shipped bin/terminal-browser")
	}
	home := t.TempDir()
	socket := filepath.Join(home, "tm")
	command := exec.Command("tmux", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-s", "agent", "-P", "-F", "#{pane_id}")
	out, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	pane := strings.TrimSpace(string(out))
	t.Cleanup(func() { exec.Command("tmux", "-S", socket, "kill-server").Run() })
	t.Setenv("HOME", home)
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("TMUX", socket+",0,0")
	t.Setenv("TMUX_PANE", pane)
	t.Setenv("AGENT_BROWSER_BROKER_TERMINAL_BROWSER", launcher)
	storage := func() (string, string, error) { return storageDirs(home) }
	root, runtimeDir, err := storage()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtimeDir) })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	b, err := resolveBackend(root, runtimeDir)
	if err != nil {
		t.Fatal(err)
	}
	call := func(id string, args ...string) (string, error) {
		t.Setenv("AGENT_BROWSER_BROKER_SESSION", id)
		var out, notice bytes.Buffer
		err := run(ctx, args, &out, &notice, storage)
		if notice.Len() > 0 {
			t.Log(strings.TrimSpace(notice.String()))
		}
		return out.String(), err
	}
	ok := func(id string, args ...string) string {
		t.Helper()
		out, err := call(id, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	t.Cleanup(func() {
		if _, err := call("a", "shutdown"); err != nil {
			t.Error(err)
		}
	})
	handler := http.NewServeMux()
	handler.HandleFunc("/one", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><label>First input<input></label><button onclick="localStorage.shared='yes'; document.cookie='shared=yes; path=/'; location.href='/auth'">Continue</button>`)
	})
	handler.HandleFunc("/two", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("shared"); err != nil {
			t.Error("cookie was not shared between tabs")
		}
		fmt.Fprint(w, `<!doctype html><style>body{background:#19375a}</style><label>Second input<input></label><a href="/attachment">Download</a><a id="slow-file" href="/slow-file">Slow file</a><a id="race-file" href="/race-file">Competing download</a><button id="later" onclick="setTimeout(() => document.querySelector('a').click(), 3000)">Later</button><p id="shared"></p><script>document.querySelector('#shared').textContent='Shared storage '+localStorage.shared</script>`)
	})
	slowEntered := make(chan struct{})
	slowFinished := make(chan struct{})
	handler.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(slowEntered)
		select {
		case <-slowFinished:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "<!doctype html><p>Slow page loaded</p>")
	})
	handler.HandleFunc("/attachment", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("shared"); err != nil {
			t.Error("download did not use shared browser authentication")
		}
		w.Header().Set("Content-Disposition", `attachment; filename="report.txt"`)
		fmt.Fprint(w, "downloaded report")
	})
	slowFileStarted, slowFileCanceled := make(chan struct{}), make(chan struct{})
	var onceStarted, onceCanceled sync.Once
	handler.HandleFunc("/slow-file", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="partial.txt"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Length", "10000000")
		fmt.Fprint(w, strings.Repeat("partial download", 4096))
		w.(http.Flusher).Flush()
		onceStarted.Do(func() { close(slowFileStarted) })
		select {
		case <-r.Context().Done():
			onceCanceled.Do(func() { close(slowFileCanceled) })
		case <-time.After(12 * time.Second):
		}
	})
	ourDownloadStarted, foreignDownloadStarted := make(chan struct{}), make(chan struct{})
	var onceOurDownload, onceForeignDownload sync.Once
	handler.HandleFunc("/other-color", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><style>body{background:#a12635}</style><a href="/foreign">Foreign report</a><button id="foreign" onclick="fetch('/compete').then(r => { if (r.ok) document.querySelector('a').click() })">Download later</button>`)
	})
	handler.HandleFunc("/compete", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-ourDownloadStarted:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	handler.HandleFunc("/foreign", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="foreign.txt"`)
		fmt.Fprint(w, "foreign tab contents")
		w.(http.Flusher).Flush()
		onceForeignDownload.Do(func() { close(foreignDownloadStarted) })
	})
	handler.HandleFunc("/race-file", func(w http.ResponseWriter, r *http.Request) {
		onceOurDownload.Do(func() { close(ourDownloadStarted) })
		select {
		case <-foreignDownloadStarted:
		case <-r.Context().Done():
			return
		}
		// Give Chromium time to emit the foreign attachment event first.
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Disposition", `attachment; filename="ours.txt"`)
		fmt.Fprint(w, "selected tab contents")
	})
	handler.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><label>Test password<input type="password"></label>`)
	})
	handler.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><p>Finished</p>`)
	})
	web := httptest.NewServer(handler)
	defer web.Close()
	if err := writeJSON(filepath.Join(root, "auth.json"), []authRule{
		{Host: "127.0.0.1", PathPrefix: "/auth", SuccessPathPrefix: "/done"},
	}); err != nil {
		t.Fatal(err)
	}
	ok("a", "open", web.URL+"/one")
	first := ok("a", "snapshot")
	if !strings.Contains(first, "First input") {
		t.Fatalf("unexpected snapshot %s", first)
	}
	refMatch := regexp.MustCompile(`textbox "First input" \[ref=(e[0-9]+)\]`).FindStringSubmatch(first)
	if len(refMatch) != 2 {
		t.Fatalf("first input ref missing from %s", first)
	}
	ok("a", "fill", "@"+refMatch[1], "test content")
	first = ok("a", "snapshot")
	// The same first-page URL in another tab must not confuse target selection.
	ok("b", "open", web.URL+"/one")
	second := ok("b", "snapshot")
	if second == first {
		t.Fatal("snapshot reference numbers overlapped")
	}
	clickRef := regexp.MustCompile(`button "Continue" \[ref=(e[0-9]+)\]`).FindStringSubmatch(first)
	if len(clickRef) != 2 {
		t.Fatal(first)
	}
	if _, err := call("b", "click", "@"+clickRef[1]); err == nil {
		t.Fatal("used a reference from another session")
	}
	if _, err := call("a", "click", "@"+clickRef[1]); !errors.Is(err, errAuth) {
		t.Fatalf("click never entered handoff: %v", err)
	}
	if _, err := call("a", "snapshot"); !errors.Is(err, errAuth) {
		t.Fatalf("authentication content accessible: %v", err)
	}
	authImage := filepath.Join(home, "auth.png")
	if _, err := call("a", "screenshot", authImage); !errors.Is(err, errAuth) {
		t.Fatalf("screenshot did not stop at authentication: %v", err)
	}
	if _, err := os.Lstat(authImage); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("screenshot published authentication content")
	}
	if _, err := call("b", "open", web.URL+"/auth"); !errors.Is(err, errAuth) {
		t.Fatalf("second challenge did not pause: %v", err)
	}
	if err := locked(root, func(s *state) error {
		a, b := s.Sessions["a"].Auth, s.Sessions["b"].Auth
		if a == nil || b == nil || a.Group != b.Group || !b.Queued {
			return errors.New("same-origin authentication challenges were not grouped")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ok("b", "resume")
	ok("b", "open", web.URL+"/two")
	ok("b", "wait", "--url", "**/two", "--timeout", "2000")
	ok("b", "fill", "input", "CSS input")
	js := ok("b", "snapshot", "-i", "--json")
	if !strings.Contains(js, `"success":true`) || !strings.Contains(js, `"snapshot":`) || !strings.Contains(js, `"refs":`) {
		t.Fatalf("unexpected JSON snapshot: %s", js)
	}
	newTab := strings.TrimSpace(ok("b", "tab", "new", web.URL+"/done", "--label", "second"))
	if !cliTabID.MatchString(newTab) {
		t.Fatalf("invalid tab ID %q", newTab)
	}
	if _, err := call("a", "tab", newTab); err == nil {
		t.Fatal("another session could select a tab")
	}
	ok("b", "tab", "t1")
	ok("b", "tab", "close", "second")
	downloadPath := filepath.Join(home, "report.txt")
	ok("b", "download", "a", downloadPath)
	if data, err := os.ReadFile(downloadPath); err != nil || string(data) != "downloaded report" {
		t.Fatalf("downloaded report: %q (%v)", data, err)
	}
	ok("b", "click", "#later")
	laterPath := filepath.Join(home, "later.txt")
	ok("b", "wait", "--download", laterPath, "--timeout", "6000")
	if data, err := os.ReadFile(laterPath); err != nil || string(data) != "downloaded report" {
		t.Fatalf("waited download: %q (%v)", data, err)
	}
	ok("other", "open", web.URL+"/other-color")
	ok("other", "click", "#foreign")
	racePath := filepath.Join(home, "ours.txt")
	ok("b", "download", "#race-file", racePath, "--timeout", "6000")
	if data, err := os.ReadFile(racePath); err != nil || string(data) != "selected tab contents" {
		t.Fatalf("competing download affected the selected tab: %q (%v)", data, err)
	}

	if _, err := call("b", "download", "#slow-file", downloadPath); !errors.Is(err, errArtifactExists) {
		t.Fatalf("expected file collision before starting a new download: %v", err)
	}
	select {
	case <-slowFileStarted:
		t.Fatal("existing path caused another download")
	default:
	}
	incomplete := filepath.Join(home, "incomplete.txt")
	if _, err := call("b", "download", "#slow-file", incomplete, "--timeout", "1800"); err == nil {
		t.Fatal("incomplete download reported success")
	} else {
		t.Logf("download timeout: %v", err)
	}
	select {
	case <-slowFileStarted:
	default:
		t.Fatal("slow transfer never started")
	}
	select {
	case <-slowFileCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("browser continued transferring after timeout")
	}
	if _, err := os.Lstat(incomplete); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("timed-out transfer published a file")
	}
	if staged, err := filepath.Glob(filepath.Join(root, ".download-*")); err != nil || len(staged) != 0 {
		t.Fatalf("timed-out download left staging files: %v (%v)", staged, err)
	}
	ok("b", "download", "a", filepath.Join(home, "after-cancel.txt"))

	orphan, err := os.MkdirTemp(root, ".download-")
	if err != nil {
		t.Fatal(err)
	}
	if err := locked(root, func(s *state) error {
		s.DownloadStaging = filepath.Base(orphan)
		return writeJSON(filepath.Join(root, "state.json"), s)
	}); err != nil {
		t.Fatal(err)
	}
	ok("b", "snapshot")
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("download staging was not recovered: %v", err)
	}

	if got := ok("b", "snapshot"); !strings.Contains(got, "Shared storage yes") {
		t.Fatal(got)
	}
	image := filepath.Join(home, "agent.png")
	otherImage := filepath.Join(home, "other.png")
	ok("b", "screenshot", image)
	ok("other", "screenshot", otherImage)
	for path, want := range map[string]color.NRGBA{image: {R: 25, G: 55, B: 90, A: 255}, otherImage: {R: 161, G: 38, B: 53, A: 255}} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		x, y := img.Bounds().Dx()/2, img.Bounds().Dy()/2
		if got := color.NRGBAModel.Convert(img.At(x, y)); got != want {
			t.Fatalf("capture %s sampled %v, want background of assigned tab %v", path, got, want)
		}
	}
	original, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call("other", "screenshot", image); !errors.Is(err, errArtifactExists) {
		t.Fatalf("screenshot collision: %v", err)
	}
	if raw, err := os.ReadFile(image); err != nil || !bytes.Equal(raw, original) {
		t.Fatal("screenshot was overwritten")
	}
	ok("other", "close")

	// Model the human's successful navigation without copying browser storage
	// or involving an enterprise identity provider in the unattended test.
	if err := locked(root, func(s *state) error {
		x := s.Sessions["a"]
		ws, err := pageWS(s.Endpoint, tab{ID: x.Tab, Target: x.Target})
		if err != nil {
			return err
		}
		v, err := b.view(s.BrowserKey, "state", nil)
		if err != nil {
			return err
		}
		if len(v.Tabs) != 3 {
			return fmt.Errorf("expected start page and two managed tabs, got %d", len(v.Tabs))
		}
		return navigate(ws, web.URL+"/done")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("a", "wait"); !errors.Is(err, errHuman) {
		t.Fatalf("completion did not return control: %v", err)
	}
	if got := ok("a", "snapshot"); !strings.Contains(got, "Finished") {
		t.Fatal(got)
	}
	ok("a", "close")
	if got := ok("b", "snapshot"); !strings.Contains(got, "Second input") {
		t.Fatal(got)
	}
	t.Run("a slow navigation permits another tab to snapshot", func(t *testing.T) {
		slowResult := make(chan error, 1)
		go func() {
			slowResult <- run(ctx, []string{"--session", "slow", "open", web.URL + "/slow"}, io.Discard, io.Discard, storage)
		}()
		select {
		case <-slowEntered:
		case err := <-slowResult:
			t.Fatalf("navigation stopped early: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("slow navigation did not start")
		}
		otherResult := make(chan error, 1)
		go func() {
			otherResult <- run(ctx, []string{"--session", "b", "snapshot"}, io.Discard, io.Discard, storage)
		}()
		// The slow response stays blocked until the snapshot returns. The
		// deadline guards against deadlock and allows for slow test runners.
		select {
		case err := <-otherResult:
			close(slowFinished)
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(8 * time.Second):
			close(slowFinished)
			t.Fatal("another tab's navigation blocked the snapshot")
		}
		if err := <-slowResult; err != nil {
			t.Fatal(err)
		}
		ok("slow", "close")
	})
	t.Run("automatic tmux presentation and return", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("Python 3 is required for the PTY fixture")
		}
		client := exec.CommandContext(ctx, python, "-c", `
import errno, os, pty, sys
pid, fd = pty.fork()
if pid == 0:
    os.environ['TERM'] = 'xterm-256color'
    os.environ.pop('TMUX', None)
    os.execvp('tmux', ['tmux', '-S', sys.argv[1], 'attach-session', '-t', 'agent'])
try:
    while os.read(fd, 65536):
        pass
except OSError as e:
    if e.errno != errno.EIO:
        raise
finally:
    os.waitpid(pid, 0)
`, socket)
		if err := client.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { client.Process.Kill(); client.Wait() }()
		m := tmux{socket}
		if err := waitFor(ctx, 3*time.Second, func() bool {
			_, _, err := m.locateClient(pane)
			return err == nil
		}); err != nil {
			t.Fatal(err)
		}
		var finished atomic.Bool
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/oidc", "/saml":
				fmt.Fprint(w, "<!doctype html><p>Approve sign-in</p>")
				if r.URL.Path == "/saml" {
					fmt.Fprint(w, `<form method="POST"><input type="hidden" name="SAMLRequest" value="fixture"><button>Continue</button></form>`)
				}
				fmt.Fprint(w, `<script>
				setInterval(async () => {
					const query = new URLSearchParams(location.search);
					if ((await fetch('/human')).status === 204) location.href = query.get('redirect_uri') || query.get('return_to')
				}, 200)
				</script>`)
			case "/human":
				if finished.Load() {
					w.WriteHeader(204)
				} else {
					w.WriteHeader(202)
				}
			}
		}))
		defer idp.Close()
		sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if finished.Load() {
				fmt.Fprint(w, "<!doctype html><p>Finished</p>")
				return
			}
			destination := "http://" + r.Host + r.URL.Path
			if r.URL.Path == "/saml" {
				http.Redirect(w, r, idp.URL+"/saml?return_to="+url.QueryEscape(destination), http.StatusFound)
				return
			}
			http.Redirect(w, r, idp.URL+"/oidc?client_id=fixture&response_type=code&scope=openid&redirect_uri="+url.QueryEscape(destination), http.StatusFound)
		}))
		defer sim.Close()
		for _, flow := range []string{"oidc", "saml"} {
			t.Run(flow, func(t *testing.T) {
				finished.Store(false)
				watchCtx, stop := context.WithTimeout(ctx, 15*time.Second)
				defer stop()
				result := make(chan error, 1)
				go func() {
					result <- run(watchCtx, []string{"--session", "human-" + flow, "open", sim.URL + "/" + flow}, io.Discard, io.Discard, storage)
				}()
				if err := waitFor(watchCtx, 8*time.Second, func() bool {
					visible := false
					locked(root, func(s *state) error {
						visible, _ = m.isVisible(s.MuxTarget)
						return nil
					})
					return visible
				}); err != nil {
					stop()
					t.Fatalf("handoff did not switch the attached client: %v", <-result)
				}
				finished.Store(true)
				if err := <-result; !errors.Is(err, errHuman) {
					t.Fatalf("automatic completion: %v", err)
				}
				if _, _, err := m.locateClient(pane); err != nil {
					t.Fatalf("client did not return to the caller: %v", err)
				}
			})
		}
	})
	ok("b", "shutdown")
	if b.daemonAlive() {
		t.Fatal("Terminal Browser still running")
	}
	if got := ok("b", "status"); !strings.Contains(got, "stopped") {
		t.Fatal(got)
	}
}
