package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const usage = `Usage:
  agent-browser-broker open <url>                Navigate the caller's dedicated tab
  agent-browser-broker snapshot [-i]              Print the accessibility tree and @e refs
  agent-browser-broker click <selector>
  agent-browser-broker fill <selector> "text"
  agent-browser-broker screenshot [file.png]      Save a new PNG file
  agent-browser-broker tab [list|new|close|tN]
  agent-browser-broker download <selector> <path> [--timeout <ms>]
  agent-browser-broker close                      Close the caller's browser session
  agent-browser-broker show | hide
  agent-browser-broker handoff --reason "Authentication required"
  agent-browser-broker resume                     Confirm human work is complete
  agent-browser-broker wait [--url <pattern> | --download [path]] [--timeout <ms>]
  agent-browser-broker [--session <id>] [--json] <command>
  agent-browser-broker status | sessions | shutdown
`

var (
	errAuth        = errors.New("authentication is pending; use agent-browser-broker show, agent-browser-broker wait or agent-browser-broker resume")
	errAuthVisible = errors.New("authentication is pending in the Terminal Browser window")
	errHuman       = errors.New("browser returned to the application; take a fresh snapshot before deciding the next action")
	errVisible     = errors.New("the browser is reserved for human interaction")
	elementRef     = regexp.MustCompile(`^@e[1-9][0-9]*$`)
	snapshotRef    = regexp.MustCompile(`\[ref=(e[1-9][0-9]*)\]`)
)

type broker struct {
	output               *output
	lock                 *os.File
	b                    backend
	m                    multiplexer
	root, id, callerPane string
	rules                []authRule
	out, notice          io.Writer
}

func (br broker) save(s *state) error {
	return writeJSON(filepath.Join(br.root, "state.json"), s)
}

func (br broker) loadBrowser(ctx context.Context, s *state, mayStart bool) (browserView, error) {
	if s.MuxTarget == "" {
		if !mayStart {
			return browserView{}, errors.New("no broker browser; run agent-browser-broker open <url>")
		}
		if br.b.daemonAlive() {
			return browserView{}, errors.New("untracked Terminal Browser daemon in broker namespace")
		}
		env, err := br.b.setup()
		if err != nil {
			return browserView{}, err
		}
		if err := br.b.profileReady(); err != nil {
			return browserView{}, err
		}
		s.MuxTarget = "agent-browser-broker-" + token()
		s.Namespace = br.b.name
		if err := br.save(s); err != nil {
			return browserView{}, err
		}
		if err := br.m.start(s.MuxTarget, br.b.launcher(), env); err != nil {
			return browserView{}, err
		}
	}
	tty, err := br.m.paneTTY(s.MuxTarget)
	if err != nil {
		return browserView{}, err
	}
	var view browserView
	var ws string
	check := func() bool {
		view, err = br.b.discover(tty)
		if err != nil {
			return false
		}
		if !br.b.ownsProfile(view.PID) {
			return false
		}
		ws, err = endpoint(view.Port)
		return err == nil
	}
	if s.BrowserKey == "" {
		if err := waitFor(ctx, 20*time.Second, check); err != nil {
			return browserView{}, errors.New("Terminal Browser startup failed; inspect its private logs and run agent-browser-broker shutdown")
		}
		s.BrowserKey, s.Endpoint = view.Key, ws
		// The initial tab establishes the one allowed Electron browser context.
		var t tab
		err = waitFor(ctx, 6*time.Second, func() bool {
			v, e := br.b.view(view.Key, "state", nil)
			if e == nil && len(v.Tabs) == 1 && targetID.MatchString(v.Tabs[0].Target) {
				t = v.Tabs[0]
				return true
			}
			return false
		})
		if err != nil {
			return browserView{}, errors.New("no initial Terminal Browser CDP target")
		}
		s.Context, err = inspectContext(ws, t)
		if err != nil {
			return browserView{}, err
		}
		if err = br.save(s); err != nil {
			return browserView{}, err
		}
	} else if !check() || view.Key != s.BrowserKey || ws != s.Endpoint {
		return browserView{}, errors.New("browser identity changed or is unavailable; run agent-browser-broker shutdown")
	}
	return view, nil
}

func findTab(v browserView, id int) (tab, bool) {
	for _, t := range v.Tabs {
		if t.ID == id {
			return t, true
		}
	}
	return tab{}, false
}

func assigned(v browserView, s *session) (tab, error) {
	if s == nil {
		return tab{}, errors.New("this session has no tab; run agent-browser-broker open <url>")
	}
	t, ok := findTab(v, s.Tab)
	if !ok || !targetID.MatchString(t.Target) || t.Target != s.Target {
		return tab{}, errors.New("assigned tab is closed or changed; run agent-browser-broker close to release the assignment")
	}
	return t, nil
}

func (br broker) allocate(ctx context.Context, s *state) (*session, tab, error) {
	v, err := br.b.view(s.BrowserKey, "open-tab", map[string]any{"url": "about:blank"})
	if err != nil || v.OpenedTab <= 0 {
		return nil, tab{}, errors.New("could not create a dedicated Terminal Browser tab")
	}
	x := &session{Tab: v.OpenedTab}
	br.numberTab(s, x)
	br.selectTab(s, x)
	if err := br.save(s); err != nil {
		return nil, tab{}, err
	}
	var t tab
	err = waitFor(ctx, 6*time.Second, func() bool {
		v, err := br.b.view(s.BrowserKey, "state", nil)
		if err != nil {
			return false
		}
		t, _ = findTab(v, x.Tab)
		return targetID.MatchString(t.Target)
	})
	if err != nil {
		return nil, tab{}, errors.New("new tab did not acquire a CDP target; run agent-browser-broker close")
	}
	contextID, err := inspectContext(s.Endpoint, t)
	if err != nil || contextID != s.Context {
		return nil, tab{}, errors.New("the tab is outside the shared browser context")
	}
	x.Target = t.Target
	return x, t, br.save(s)
}

func (br broker) show(s *state, t tab) error {
	if s.Visible != nil && s.Visible.Owner != br.id {
		return errVisible
	}
	f, err := br.activity(syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer f.Close()
	v, err := br.b.view(s.BrowserKey, "activate-tab", map[string]any{"tab": t.ID})
	if current, _ := findTab(v, t.ID); err != nil || !current.Active || current.Target != t.Target {
		return errors.New("Terminal Browser could not activate the requested tab")
	}
	if s.Visible != nil {
		visible, err := br.m.isVisible(s.MuxTarget)
		if err != nil {
			return err
		}
		if visible {
			if m, ok := br.m.(tmux); ok {
				return m.refocusDisplay(s.MuxTarget)
			}
			return nil
		}
	}
	client, back, err := br.m.locateClient(br.callerPane)
	if err != nil {
		return err
	}
	return br.focusPresentation(s, client, back)
}

func (br broker) focusPresentation(s *state, client, back string) error {
	if err := br.m.focus(client, back, s.MuxTarget); err != nil {
		return err
	}
	s.Visible = &presentation{br.id, client, back}
	if err := br.save(s); err != nil {
		s.Visible = nil
		return errors.Join(err, br.m.restore(client, back, s.MuxTarget))
	}
	return nil
}

func (br broker) hide(s *state) error {
	if s.Visible == nil {
		return nil
	}
	if s.Visible.Owner != br.id {
		return errVisible
	}
	visible, err := br.m.isVisible(s.MuxTarget)
	if err != nil {
		return err
	}
	if visible {
		if err := br.m.restore(s.Visible.Client, s.Visible.Back, s.MuxTarget); err != nil {
			return err
		}
		if visible, err := br.m.isVisible(s.MuxTarget); err != nil || visible {
			return errors.New("another client may be viewing the broker; switch back before resuming")
		}
	}
	s.Visible = nil
	return br.save(s)
}

func (br broker) pause(s *state, x *session, t tab, w *authWait) error {
	w.Since = time.Now()
	x.Auth, x.Refs = w, nil
	return br.presentAuth(s, x, t)
}

func (br broker) presentAuth(s *state, x *session, t tab) error {
	w := x.Auth
	w.Queued = false
	for id, other := range s.Sessions {
		if id == br.id || other.Auth == nil || other.Auth.Group != w.Group {
			continue
		}
		if other.Auth.Since.Before(w.Since) || other.Auth.Since.Equal(w.Since) && id < br.id {
			w.Queued = true
			break
		}
	}
	if err := br.save(s); err != nil {
		return err
	}
	if w.Manual || w.Presented || w.Queued || s.Visible != nil && s.Visible.Owner != br.id {
		return errAuth
	}
	if err := br.show(s, t); err != nil {
		if !errors.Is(err, errBusy) {
			fmt.Fprintln(br.notice, "Authentication detected. Automatic display was unavailable.")
		}
		return errAuth
	}
	w.Presented = true
	if err := br.save(s); err != nil {
		return err
	}
	fmt.Fprintln(br.notice, "Authentication detected. Complete it in Terminal Browser.")
	if !w.canAutoReturn() {
		return errAuth
	}
	return errAuthVisible
}

func (br broker) poll(s *state, x *session, t tab, o observation) error {
	if x.Auth == nil {
		if w := detectAuth(o, x.Origin, br.rules); w != nil {
			w.setDefaultReturn(x, o)
			return br.pause(s, x, t, w)
		}
		if loadedOK(o) {
			if u, err := webURL(o.URL); err == nil && origin(u) == x.Origin {
				if path := pathFingerprint(u); x.AppPath != path || x.AppDocument != o.Document {
					x.AppPath, x.AppDocument = path, o.Document
					return br.save(s)
				}
			}
		}
		return nil
	}
	if !returned(x.Auth, o, br.rules, time.Now()) {
		return br.presentAuth(s, x, t)
	}
	if s.Visible != nil && s.Visible.Owner == br.id {
		if err := br.hide(s); err != nil {
			return err
		}
	}
	x.Auth, x.Refs = nil, nil
	if err := br.save(s); err != nil {
		return err
	}
	return errHuman
}

func (br broker) ensureAgent(s *state, x *session, allowStart bool) error {
	if x.Agent != "" && br.b.agentListening(x) {
		return nil
	}
	if !allowStart {
		return errors.New("the snapshot session has expired; run agent-browser-broker snapshot")
	}
	if err := br.b.stopAgent(x); err != nil {
		return err
	}
	x.Agent, x.Refs = "a-"+token(), nil
	if err := br.save(s); err != nil {
		return err
	}
	return br.browserIO(s, syscall.LOCK_SH, func() error { return br.b.startAgent(x, s.Endpoint) })
}

func (br broker) dispatch(ctx context.Context, s *state, r request) error {
	if r.cmd == "sessions" || r.cmd == "status" {
		return br.report(s, r.cmd)
	}
	if r.cmd == "shutdown" {
		return br.shutdown(ctx, s)
	}
	// Fail quickly if a browser-wide transfer or shutdown owns the activity lock.
	active, err := br.activity(syscall.LOCK_SH)
	if err != nil {
		return err
	}
	active.Close()
	if s.Visible != nil && s.MuxKind == "tmux" {
		visible, err := br.m.isVisible(s.MuxTarget)
		if err != nil {
			return err
		}
		if !visible {
			s.Visible = nil
			if err := br.save(s); err != nil {
				return err
			}
		}
	}
	v, err := br.loadBrowser(ctx, s, r.cmd == "open" || r.cmd == "tab" && r.args[0] == "new")
	if err != nil {
		return err
	}
	if err := br.recoverDownload(s); err != nil {
		return err
	}

	x := s.Sessions[br.id]
	if x != nil && x.Handle == 0 {
		br.numberTab(s, x)
		if err := br.save(s); err != nil {
			return err
		}
	}
	if r.cmd == "tab" {
		return br.tabCommand(ctx, s, v, r)
	}
	t, err := assigned(v, x)
	if r.cmd == "close" {
		if x == nil {
			return nil
		}
		visible, visibilityErr := br.m.isVisible(s.MuxTarget)
		if visibilityErr != nil {
			return visibilityErr
		}
		if s.Visible != nil || visible {
			return errVisible
		}
		for _, tab := range ownedTabs(s, br.id) {
			if err := br.closeTab(s, v, tab); err != nil {
				return err
			}
		}
		br.output.result(map[string]bool{"closed": true})
		return nil
	}
	if r.cmd == "hide" {
		return br.hide(s)
	}
	if x == nil && r.cmd == "open" {
		visible, visibilityErr := br.m.isVisible(s.MuxTarget)
		if visibilityErr != nil {
			return visibilityErr
		}
		if s.Visible != nil || visible {
			return errVisible
		}
		x, t, err = br.allocate(ctx, s)
	}
	if err != nil {
		return err
	}
	if r.cmd == "show" {
		if s.Visible != nil && s.Visible.Owner != br.id {
			return errVisible
		}
		x.Refs = nil
		if err := br.save(s); err != nil {
			return err
		}
		if err := br.show(s, t); err != nil {
			return err
		}
		if x.Auth != nil {
			x.Auth.Presented = true
			return br.save(s)
		}
		return nil
	}
	if r.cmd == "handoff" {
		x.Auth, x.Refs = &authWait{Group: token(), Manual: true}, nil
		if err := br.save(s); err != nil {
			return err
		}
		return br.show(s, t)
	}
	if r.cmd == "resume" {
		if s.Visible != nil && s.Visible.Owner == br.id {
			if err := br.hide(s); err != nil {
				return err
			}
		}
		x.ResumeNavigation = x.Auth != nil || x.ResumeNavigation
		x.Auth, x.Refs = nil, nil
		return br.save(s)
	}

	ws, err := pageWS(s.Endpoint, t)
	if err != nil {
		return err
	}
	o, err := br.probe(s, x, ws)
	if err != nil {
		if x.Auth != nil && !errors.Is(err, errBusy) {
			return errAuth
		}
		return err
	}
	if !(r.cmd == "open" && x.Auth == nil && x.ResumeNavigation) {
		if err := br.poll(s, x, t, o); err != nil {
			return err
		}
	}
	if r.cmd == "wait" && !r.waitDownload {
		if r.url != nil && !r.url.MatchString(o.URL) {
			return errWaitingURL
		}
		br.output.result(map[string]any{"url": safePageURL(o.URL)})
		return nil
	}
	visible, err := br.m.isVisible(s.MuxTarget)
	if err != nil {
		return err
	}
	if s.Visible != nil || visible {
		return errVisible
	}
	switch r.cmd {
	case "open":
		return br.open(ctx, s, x, t, r.args[0], r.timeout)
	case "snapshot":
		return br.snapshot(s, x, t, ws, o, r)
	case "click", "fill":
		err = br.mutate(s, x, o, r)
	case "wait", "download":
		err = br.download(ctx, s, x, t, ws, o, r)
		if err == nil || errors.Is(err, errAuth) || errors.Is(err, errAuthVisible) || errors.Is(err, errHuman) {
			return err
		}
	case "screenshot":
		return br.screenshot(ctx, s, x, t, ws, o, r.args)
	}
	// A click or download may have taken effect even if the reply was lost.
	// Check for a challenge without ever sending the operation twice.
	for i := 0; i < 5; i++ {
		if i != 0 {
			if delayErr := br.browserIO(s, syscall.LOCK_SH, func() error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(250 * time.Millisecond):
					return nil
				}
			}); delayErr != nil {
				// The click may already have succeeded. A newly started
				// exclusive operation must not turn it into a retryable failure.
				if errors.Is(delayErr, errBusy) {
					break
				}
				return errors.Join(err, delayErr)
			}
		}
		current, probeErr := br.probe(s, x, ws)
		if probeErr == nil {
			if authErr := br.poll(s, x, t, current); authErr != nil {
				return authErr
			}
		}
	}
	return err
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func (br broker) snapshot(s *state, x *session, t tab, ws string, before observation, r request) error {
	if err := br.ensureAgent(s, x, true); err != nil {
		return err
	}
	previous := map[string]string{}
	if x.Document == before.Document {
		for public, native := range x.Refs {
			previous[strings.TrimPrefix(native, "@")] = strings.TrimPrefix(public, "@")
		}
	}
	x.Refs = nil
	if err := br.save(s); err != nil {
		return err
	}
	var reply struct {
		Snapshot string
		Refs     map[string]json.RawMessage
	}
	if err := br.browserIO(s, syscall.LOCK_SH, func() error {
		return br.b.agent(x, "snapshot", map[string]any{"interactive": r.interactive, "compact": r.compact}, &reply)
	}); err != nil {
		return err
	}
	o, err := br.probe(s, x, ws)
	if err != nil {
		return err
	}
	if err := br.poll(s, x, t, o); err != nil {
		return err
	}
	if o.Document != before.Document {
		return errors.New("page changed during snapshot; run agent-browser-broker snapshot again")
	}
	x.Document, x.Refs = o.Document, map[string]string{}
	mapped := make(map[string]string)
	tree := snapshotRef.ReplaceAllStringFunc(reply.Snapshot, func(match string) string {
		source := snapshotRef.FindStringSubmatch(match)[1]
		if _, ok := reply.Refs[source]; !ok {
			return match
		}
		if mapped[source] == "" {
			mapped[source] = previous[source]
			if mapped[source] == "" {
				s.NextRef++
				mapped[source] = fmt.Sprintf("e%d", s.NextRef)
			}
			x.Refs["@"+mapped[source]] = "@" + source
		}
		return "[ref=" + mapped[source] + "]"
	})
	if err := br.save(s); err != nil {
		return err
	}
	if br.output.json {
		refs := map[string]json.RawMessage{}
		for source, newID := range mapped {
			refs[newID] = reply.Refs[source]
		}
		br.output.result(map[string]any{"snapshot": printable(tree), "refs": refs, "origin": safePageURL(o.URL)})
		return nil
	}
	_, err = fmt.Fprintln(br.out, printable(tree))
	return err
}

func (br broker) selector(s *state, x *session, o observation, value string) (string, error) {
	ref := elementRef.MatchString(value)
	if ref {
		mapped := x.Refs[value]
		if mapped == "" || x.Document != o.Document {
			return "", errors.New("reference is absent, stale, or belongs to a different session; run agent-browser-broker snapshot")
		}
		value = mapped
	}
	if err := br.ensureAgent(s, x, !ref); err != nil {
		return "", err
	}
	return value, nil
}

func (br broker) mutate(s *state, x *session, o observation, r request) error {
	selector, err := br.selector(s, x, o, r.args[0])
	if err != nil {
		return err
	}
	args := map[string]any{"selector": selector}
	if r.cmd == "fill" {
		args["value"] = r.args[1]
	}
	var result map[string]any
	if err := br.browserIO(s, syscall.LOCK_SH, func() error { return br.b.agent(x, r.cmd, args, &result) }); err != nil {
		x.Refs = nil
		return errors.Join(err, br.save(s))
	}
	for _, key := range []string{"clicked", "filled"} {
		if _, ok := result[key].(string); ok {
			result[key] = r.args[0]
		}
	}
	br.output.result(result)
	return nil
}

func (br broker) report(s *state, cmd string) error {
	if cmd == "status" {
		status := "stopped"
		if s.MuxTarget != "" {
			status = "unavailable"
			if tty, err := br.m.paneTTY(s.MuxTarget); err == nil {
				if v, err := br.b.discover(tty); err == nil && v.Key == s.BrowserKey {
					status = "hidden"
					if visible, err := br.m.isVisible(s.MuxTarget); err != nil {
						status = "unavailable"
					} else if visible {
						status = "visible"
					}
				}
			}
		}
		if br.output.json {
			result := map[string]any{"browser": status}
			if x := s.Sessions[br.id]; x != nil {
				result["session"] = br.id
				result["tab"] = x.Tab
				result["state"] = sessionStatus(x)
			}
			br.output.result(result)
			return nil
		}
		fmt.Fprintln(br.out, "browser", status)
		if x := s.Sessions[br.id]; x != nil {
			fmt.Fprintf(br.out, "session %s tab %d %s\n", br.id, x.Tab, sessionStatus(x))
		}
		return nil
	}
	ids := make([]string, 0, len(s.Sessions))
	for id := range s.Sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if br.output.json {
		rows := []map[string]any{}
		for _, id := range ids {
			x := s.Sessions[id]
			rows = append(rows, map[string]any{"session": id, "tab": x.Tab, "state": sessionStatus(x)})
		}
		br.output.result(map[string]any{"sessions": rows})
		return nil
	}
	for _, id := range ids {
		x := s.Sessions[id]
		fmt.Fprintf(br.out, "%s\ttab=%d\t%s\n", id, x.Tab, sessionStatus(x))
	}
	return nil
}

func sessionStatus(x *session) string {
	if x.Auth != nil {
		return "handoff"
	}
	if x.Target == "" {
		return "incomplete"
	}
	return "assigned"
}

func (br broker) shutdown(ctx context.Context, s *state) error {
	if s.MuxTarget == "" {
		return nil
	}
	if err := br.browserIO(s, syscall.LOCK_EX, func() error {
		for id := range s.Sessions {
			for _, x := range ownedTabs(s, id) {
				if err := br.b.stopAgent(x); err != nil {
					return err
				}
			}
		}
		if br.b.daemonAlive() {
			if err := br.b.requestShutdown(); err != nil {
				return err
			}
			if err := waitFor(ctx, 10*time.Second, func() bool { return !br.b.daemonAlive() }); err != nil {
				return err
			}
		}
		return errors.Join(br.m.destroy(s.MuxTarget), br.removeDownloadStage(s))
	}); err != nil {
		return err
	}
	// Keep reference IDs monotonic across browser generations.
	*s = state{NextRef: s.NextRef, Sessions: map[string]*session{}}
	return br.save(s)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, storage func() (string, string, error)) (runErr error) {
	r, err := parse(args)
	result := &output{json: r.json, writer: stdout}
	defer func() { runErr = result.emit(runErr) }()
	if err != nil {
		return err
	}
	if r.cmd == "help" || r.cmd == "--help" || r.cmd == "-h" {
		if result.json {
			result.result(map[string]string{"help": usage})
		} else {
			fmt.Fprint(stdout, usage)
		}
		return nil
	}
	root, runtimeDir, err := storage()
	if err != nil {
		return err
	}
	caller := currentMux()
	id := r.id
	if id == "" {
		id = os.Getenv("AGENT_BROWSER_BROKER_SESSION")
	}
	if id == "" {
		id = caller.sessionID()
	}
	if id != "" && !safeID.MatchString(id) {
		return errors.New("invalid AGENT_BROWSER_BROKER_SESSION")
	}

	step := func(r request) error {
		if err := checkActionPolicy(r); err != nil {
			return err
		}
		if id != "" && r.cmd != "status" && r.cmd != "sessions" && r.cmd != "shutdown" {
			f, err := lockFile(filepath.Join(root, "session-"+id+".lock"), syscall.LOCK_EX|syscall.LOCK_NB)
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return fmt.Errorf("session %s: %w", id, errBusy)
			}
			if err != nil {
				return err
			}
			defer f.Close()
		}
		return withState(root, func(s *state, lock *os.File) error {
			if s.MuxTarget == "" {
				switch r.cmd {
				case "status":
					if result.json {
						result.result(map[string]string{"browser": "stopped"})
					} else {
						fmt.Fprintln(stdout, "browser stopped")
					}
					return nil
				case "tab":
					if r.args[0] == "list" {
						if result.json {
							result.result(map[string]any{"tabs": []tabResult{}})
						}
						return nil
					}
				case "sessions", "shutdown":
					return nil
				}
			}
			m, err := caller.bind(s)
			if err != nil {
				return err
			}
			if id == "" && r.cmd != "sessions" && r.cmd != "status" && r.cmd != "shutdown" {
				return errors.New("no caller pane; set AGENT_BROWSER_BROKER_SESSION")
			}
			var b backend
			if r.cmd == "shutdown" || r.cmd == "status" || r.cmd == "sessions" {
				if !backendName.MatchString(s.Namespace) {
					return errors.New("invalid Terminal Browser namespace")
				}
				b = localBackend("", s.Namespace, root, runtimeDir)
			} else {
				b, err = resolveBackend(root, runtimeDir)
				if err != nil {
					return err
				}
				if s.Namespace != "" && s.Namespace != b.name {
					return errors.New("the running browser belongs to a different Terminal Browser installation")
				}
			}
			var rules []authRule
			switch r.cmd {
			case "open", "snapshot", "click", "fill", "screenshot", "wait", "tab", "download":
				rules, err = readRules(root)
				if err != nil {
					return err
				}
			}
			br := broker{b: b, m: m, root: root, id: id, callerPane: caller.pane, rules: rules, out: stdout, notice: stderr, output: result, lock: lock}
			return br.dispatch(ctx, s, r)
		})
	}
	seenAuth := false
	var urlTimeout <-chan time.Time
	if r.cmd == "wait" && r.url != nil {
		timer := time.NewTimer(r.timeout)
		defer timer.Stop()
		urlTimeout = timer.C
		for {
			err := step(r)
			if errors.Is(err, errAuthVisible) {
				seenAuth = true
				break
			}
			if !errors.Is(err, errWaitingURL) && !errors.Is(err, errBusy) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-urlTimeout:
				return errors.New("timed out waiting for URL")
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if !seenAuth && (r.cmd != "wait" || r.waitDownload) {
		err := step(r)
		if !errors.Is(err, errAuthVisible) {
			return err
		}
		seenAuth = true
	}
	if seenAuth {
		r.cmd, r.args, r.url, r.waitDownload = "wait", nil, nil, false
	}
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		err := step(r)
		switch {
		case errors.Is(err, errBusy):
		case errors.Is(err, errAuth), errors.Is(err, errAuthVisible):
			seenAuth = true
		case err != nil:
			return err
		case seenAuth:
			return errHuman
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-urlTimeout:
			return errAuth
		case <-time.After(time.Second):
		}
	}
	if seenAuth {
		return errAuth
	}
	return errors.New("agent-browser-broker wait timed out")
}

func main() {
	syscall.Umask(0077)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, locateStorage); err != nil {
		fmt.Fprintln(os.Stderr, "agent-browser-broker:", err)
		switch {
		case errors.Is(err, errAuth), errors.Is(err, errAuthVisible), errors.Is(err, errVisible):
			os.Exit(75)
		case errors.Is(err, errHuman):
			os.Exit(76)
		default:
			os.Exit(1)
		}
	}
}
