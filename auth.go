package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type authWait struct {
	Group           string
	Manual          bool
	Queued          bool
	Presented       bool
	Since           time.Time
	ReturnTo        string
	SuccessPath     string
	AppPath         string  `json:",omitempty"`
	AppDocument     float64 `json:",omitempty"`
	ChallengeDoc    float64 `json:",omitempty"`
	Candidate       time.Time
	Document        float64
	SuccessSelector string
}

type authRule struct {
	Host              string `json:"host"`
	PathPrefix        string `json:"path_prefix"`
	Group             string `json:"group"`
	ReturnOrigin      string `json:"return_origin"`
	SuccessPathPrefix string `json:"success_path_prefix"`
	SuccessSelector   string `json:"success_selector"`
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func readRules(root string) ([]authRule, error) {
	f, err := privateFile(filepath.Join(root, "auth.json"), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rules []authRule
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if d.Decode(&rules) != nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid auth.json")
	}
	for _, r := range rules {
		host := strings.TrimPrefix(r.Host, "*.")
		if !safeID.MatchString(host) || strings.Contains(host, "..") ||
			(r.Group != "" && !safeID.MatchString(r.Group)) ||
			!validPrefix(r.PathPrefix) || !validPrefix(r.SuccessPathPrefix) || len(r.SuccessSelector) > 8192 {
			return nil, errors.New("invalid authentication rule")
		}
		if r.ReturnOrigin != "" {
			u, err := webURL(r.ReturnOrigin)
			if err != nil || r.ReturnOrigin != origin(u) {
				return nil, errors.New("return_origin must be an HTTP(S) origin")
			}
		}
	}
	return rules, nil
}

func validPrefix(s string) bool {
	return s == "" || (strings.HasPrefix(s, "/") && !strings.ContainsAny(s, "?#\r\n"))
}

func hostMatches(pattern, host string) bool {
	pattern, host = strings.ToLower(pattern), strings.ToLower(host)
	if strings.HasPrefix(pattern, "*.") {
		return strings.HasSuffix(host, pattern[1:])
	}
	return pattern == host
}

// Recognize authorization requests on custom domains and same-origin proxies.
// The broker hands off the page without interpreting the request payload.
func federatedSignIn(q url.Values, crossOrigin bool) bool {
	if q.Get("SAMLRequest") != "" {
		return true
	}
	if q.Get("client_id") == "" || q.Get("prompt") == "none" || q.Has("code") ||
		q.Has("id_token") || q.Has("access_token") || q.Has("error") || q.Has("SAMLResponse") {
		return false
	}
	if q.Get("request") != "" || q.Get("request_uri") != "" {
		return true
	}
	if slices.ContainsFunc(strings.Fields(q.Get("response_type")), func(token string) bool {
		return token == "code" || token == "id_token" || token == "token" || token == "none"
	}) {
		return true
	}
	// Some OAuth endpoints omit response_type and default to code.
	return crossOrigin && q.Get("redirect_uri") != ""
}

func detectAuth(o observation, expected string, rules []authRule) *authWait {
	u, err := webURL(o.URL)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	for _, r := range rules {
		if hostMatches(r.Host, host) && strings.HasPrefix(u.Path, r.PathPrefix) {
			group := r.Group
			if group == "" {
				group = host
			}
			ret := r.ReturnOrigin
			if ret == "" {
				ret = expected
			}
			return &authWait{Group: group, ReturnTo: ret, SuccessPath: r.SuccessPathPrefix, SuccessSelector: r.SuccessSelector}
		}
	}

	path := strings.ToLower(u.Path)
	known := host == "accounts.google.com" || host == "login.microsoftonline.com" ||
		host == "login.microsoft.com" || host == "login.live.com" ||
		(host == "github.com" && (path == "/login" || strings.HasPrefix(path, "/login/") ||
			strings.HasPrefix(path, "/session") || strings.HasPrefix(path, "/oauth/authorize")))
	for _, suffix := range []string{".okta.com", ".okta-emea.com", ".oktapreview.com", ".okta-gov.com"} {
		known = known || strings.HasSuffix(host, suffix)
	}
	query := u.Query()
	crossOrigin := expected != "" && expected != origin(u)
	signInURL := known && query.Get("prompt") != "none" || federatedSignIn(query, crossOrigin)
	if !signInURL && !o.Challenge && !o.Captcha && !o.SAMLRequest {
		return nil
	}
	// Separate known Entra tenants where the endpoint exposes one.
	group := host
	if host == "login.microsoftonline.com" {
		tenant, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if safeID.MatchString(tenant) {
			group += "/" + tenant
		}
	}
	// Generic challenge pages on unrelated ports must not share a queue key.
	if !known {
		group = u.Host
	}
	return &authWait{Group: group, ReturnTo: expected}
}

// Save only a path fingerprint. Authentication URLs may contain sensitive values.
func pathFingerprint(u *url.URL) string {
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(path)))
}

func loadedOK(o observation) bool {
	return o.Loaded && o.Status >= 200 && o.Status < 300 && o.Document > 0
}

func (w *authWait) setDefaultReturn(x *session, o observation) {
	if w.SuccessPath != "" || w.SuccessSelector != "" || w.ReturnTo == "" || w.ReturnTo != x.Origin || x.AppPath == "" {
		return
	}
	u, err := webURL(o.URL)
	if err != nil || origin(u) == w.ReturnTo && pathFingerprint(u) == x.AppPath {
		return
	}
	w.AppPath, w.AppDocument, w.ChallengeDoc = x.AppPath, x.AppDocument, o.Document
}

func (w *authWait) canAutoReturn() bool {
	return !w.Manual && w.ReturnTo != "" && (w.SuccessPath != "" || w.SuccessSelector != "" || w.AppPath != "")
}

func returned(w *authWait, o observation, rules []authRule, now time.Time) bool {
	u, err := webURL(o.URL)
	match := w.canAutoReturn() && err == nil && origin(u) == w.ReturnTo && !o.AuthRelay &&
		detectAuth(o, w.ReturnTo, rules) == nil
	if match {
		query := u.Query()
		fragment, _ := url.ParseQuery(u.Fragment)
		match = !query.Has("error") && !query.Has("SAMLResponse") && !fragment.Has("error")
	}
	if match && w.AppPath != "" {
		// Require a fresh document on the known application path. A restored
		// pre-login page or a URL carrying callback parameters is ambiguous.
		match = loadedOK(o) && o.Document != w.AppDocument && o.Document != w.ChallengeDoc &&
			u.RawQuery == "" && u.Fragment == "" && pathFingerprint(u) == w.AppPath
	} else if match {
		match = o.Ready && o.Status < 400 && strings.HasPrefix(u.Path, w.SuccessPath) &&
			(w.SuccessSelector == "" || o.Success)
	}
	if !match {
		w.Candidate = time.Time{}
		return false
	}
	if w.Candidate.IsZero() || w.Document != o.Document {
		w.Candidate, w.Document = now, o.Document
		return false
	}
	return now.Sub(w.Candidate) >= 750*time.Millisecond
}
