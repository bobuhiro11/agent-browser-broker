package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

var targetID = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
var browserWSPath = regexp.MustCompile(`^/devtools/browser/[a-zA-Z0-9-]+$`)

func endpoint(port int) (string, error) {
	if port <= 0 || port > 65535 {
		return "", errors.New("Terminal Browser did not provide a local CDP port")
	}
	host := "127.0.0.1:" + strconv.Itoa(port)
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get("http://" + host + "/json/version")
	if err != nil {
		return "", errors.New("Terminal Browser CDP endpoint is unavailable")
	}
	defer resp.Body.Close()
	var info struct {
		WebSocket string `json:"webSocketDebuggerUrl"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&info) != nil {
		return "", errors.New("invalid response from local CDP discovery")
	}
	ws, err := url.Parse(info.WebSocket)
	if err != nil || ws.Host != host || ws.Scheme != "ws" || ws.User != nil ||
		ws.RawQuery != "" || ws.Fragment != "" || ws.RawPath != "" || !browserWSPath.MatchString(ws.Path) {
		return "", errors.New("CDP discovery did not advertise the expected IPv4 loopback endpoint")
	}
	return ws.String(), nil
}

func cdpRequest(ws, method string, params any, out any) error {
	return cdpRequestTimeout(ws, method, params, out, 4*time.Second)
}

func cdpRequestTimeout(ws, method string, params any, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return cdpRequestContext(ctx, ws, method, params, out, 2<<20)
}

func cdpRequestContext(ctx context.Context, ws, method string, params, out any, limit int64) error {
	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	c, resp, err := dialer.DialContext(ctx, ws, nil)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return errors.New("could not connect to local CDP")
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	c.SetReadLimit(limit)
	c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if deadline, ok := ctx.Deadline(); ok {
		c.SetReadDeadline(deadline)
	}
	if err := c.WriteJSON(map[string]any{"id": 1, "method": method, "params": params}); err != nil {
		return errors.New("local CDP write failed")
	}
	for {
		var reply struct {
			ID     int
			Error  json.RawMessage
			Result json.RawMessage
		}
		if err := c.ReadJSON(&reply); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("local CDP did not reply: " + method)
		}
		if reply.ID != 1 {
			continue
		}
		if len(reply.Error) != 0 || json.Unmarshal(reply.Result, out) != nil {
			return errors.New("local CDP rejected " + method)
		}
		return nil
	}
}

func pageWS(endpoint string, t tab) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !targetID.MatchString(t.Target) {
		return "", errors.New("Terminal Browser tab has no verified CDP target ID")
	}
	u.Path = "/devtools/page/" + t.Target
	return u.String(), nil
}

func inspectContext(ws string, t tab) (string, error) {
	var reply struct {
		TargetInfos []struct {
			TargetID         string
			BrowserContextID string
			Type             string
		}
	}
	if err := cdpRequest(ws, "Target.getTargets", map[string]any{}, &reply); err != nil {
		return "", err
	}
	for _, row := range reply.TargetInfos {
		if row.TargetID == t.Target && (row.Type == "page" || row.Type == "webview") {
			return row.BrowserContextID, nil
		}
	}
	return "", errors.New("the assigned target is no longer present")
}

func navigate(ws, destination string) error {
	_, err := navigateDocument(ws, destination, defaultTimeout)
	return err
}

func navigateDocument(ws, destination string, timeout time.Duration) (bool, error) {
	var response struct {
		FrameID    string
		LoaderID   string
		ErrorText  string
		IsDownload bool
	}
	err := cdpRequestTimeout(ws, "Page.navigate", map[string]string{"url": destination}, &response, timeout)
	if err != nil || response.FrameID == "" || response.ErrorText != "" || response.IsDownload {
		return false, errors.New("navigation failed or was interrupted; check the tab before retrying")
	}
	return response.LoaderID != "", nil
}

// Return only the location and challenge signals, never field values, HTML,
// cookies, response headers or web storage. The location stays in memory.
const pageProbe = `((successSelector) => {
  const visible = e => e.getClientRects().length !== 0 &&
    getComputedStyle(e).visibility === 'visible' && !e.disabled;
  const match = s => Array.from(document.querySelectorAll(s)).some(visible);
  const posts = Array.from(document.querySelectorAll('form[method="post" i]'));
  const hidden = (form, name) => form.querySelector('input[type="hidden"][name="' + name + '"]') !== null;
  const submit = form => Array.from(form.querySelectorAll('button, input')).some(
    e => (e.type === 'submit' || e.type === 'image') && visible(e)
  );
  return {
    url: location.href,
    title: document.title,
    document: performance.timeOrigin,
    ready: document.readyState !== 'loading',
    loaded: document.readyState === 'complete',
    status: performance.getEntriesByType("navigation")[0]?.responseStatus || 0,
    success: !!successSelector && match(successSelector),
    challenge: match('input[type="password"], input[autocomplete~="one-time-code" i], input[autocomplete~="webauthn" i]'),
    captcha: match('iframe[src*="/recaptcha/"], iframe[src*="hcaptcha.com"], iframe[src*="challenges.cloudflare.com"]'),
    samlRequest: posts.some(form => hidden(form, 'SAMLRequest') && submit(form)),
    authRelay: posts.some(form => hidden(form, 'SAMLResponse') ||
      hidden(form, 'id_token') || hidden(form, 'access_token') ||
      (hidden(form, 'state') && (hidden(form, 'code') || hidden(form, 'error'))))
  };
})`

type observation struct {
	URL         string
	Title       string
	Document    float64
	Ready       bool
	Loaded      bool
	Challenge   bool
	Captcha     bool
	SAMLRequest bool
	AuthRelay   bool
	Success     bool
	Status      int
}

func inspectPage(ws string) (observation, error) { return inspectPageWithSelector(ws, "") }

func inspectPageWithSelector(ws, selector string) (observation, error) {
	encoded, _ := json.Marshal(selector)
	var reply struct {
		Result           struct{ Value observation }
		ExceptionDetails json.RawMessage
	}
	err := cdpRequest(ws, "Runtime.evaluate", map[string]any{
		"expression": pageProbe + "(" + string(encoded) + ")", "returnByValue": true,
	}, &reply)
	if err != nil || len(reply.ExceptionDetails) != 0 || reply.Result.Value.Document <= 0 {
		return observation{}, errors.New("could not inspect tab; use show or handoff to inspect it")
	}
	return reply.Result.Value, nil
}

func webURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(s, "\\\r\n\t") || len(s) > 8192 {
		return nil, errors.New("an absolute HTTP(S) URL without embedded credentials is required")
	}
	return u, nil
}

func origin(u *url.URL) string {
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host
}

func waitFor(ctx context.Context, timeout time.Duration, ready func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if ready() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for browser infrastructure")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func safePageURL(value string) string {
	u, err := webURL(value)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	u.ForceQuery = false
	return u.String()
}
