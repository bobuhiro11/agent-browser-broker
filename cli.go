package main

import (
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const defaultTimeout = 25 * time.Second

type request struct {
	policyPath, confirmActions   string
	cmd, id, label, downloadPath string
	waitDownload                 bool
	args                         []string
	json, interactive, compact   bool
	timeout                      time.Duration
	url                          *regexp.Regexp
}

func parse(args []string) (request, error) {
	r := request{timeout: defaultTimeout}
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--action-policy", "--confirm-actions":
			flag := args[i]
			i++
			if i >= len(args) || args[i] == "" || strings.HasPrefix(args[i], "-") {
				return r, errors.New(flag + " requires a value")
			}
			if flag == "--action-policy" {
				r.policyPath = args[i]
			} else {
				r.confirmActions = args[i]
			}
		case "--json":
			r.json = true
		case "--session":
			i++
			if i >= len(args) || !safeID.MatchString(args[i]) {
				return r, errors.New("--session requires a valid session ID")
			}
			r.id = args[i]
		case "--":
			positional = append(positional, args[i+1:]...)
			i = len(args)
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) == 0 {
		r.cmd = "help"
		return r, nil
	}
	r.cmd, r.args = positional[0], positional[1:]
	valid := len(r.args) == 0
	selector := func(v string) bool {
		return v != "" && len(v) <= 8192 && !strings.HasPrefix(v, "-") &&
			(!strings.HasPrefix(v, "@") || elementRef.MatchString(v))
	}
	switch r.cmd {
	case "help", "--help", "-h", "close", "show", "hide", "resume", "status", "sessions", "shutdown":
	case "open":
		valid = len(r.args) == 1
		if valid {
			_, err := webURL(r.args[0])
			if err != nil {
				return r, err
			}
		}
	case "snapshot":
		valid = true
		for _, arg := range r.args {
			switch arg {
			case "-i", "--interactive":
				r.interactive = true
			case "-c", "--compact":
				r.compact = true
			default:
				valid = false
			}
		}
	case "click":
		valid = len(r.args) == 1 && selector(r.args[0])
	case "fill", "download":
		if r.cmd == "download" && len(r.args) == 4 && r.args[2] == "--timeout" {
			ms, err := strconv.Atoi(r.args[3])
			if err != nil || ms < 1 || ms > 600000 {
				return r, errors.New("--timeout requires 1–600000 milliseconds")
			}
			r.timeout = time.Duration(ms) * time.Millisecond
			r.args = r.args[:2]
		}
		valid = len(r.args) == 2 && selector(r.args[0]) &&
			!strings.HasPrefix(r.args[1], "--") && len(r.args[1]) <= 65536
		if valid && r.cmd == "download" {
			valid = r.args[1] != "" && !strings.HasSuffix(r.args[1], "/")
		}
	case "screenshot":
		valid = len(r.args) <= 1
		if len(r.args) == 1 {
			valid = !strings.HasPrefix(r.args[0], "-") && strings.EqualFold(filepath.Ext(r.args[0]), ".png")
		}
	case "wait":
		for i := 0; i < len(r.args); i += 2 {
			if r.args[i] == "--download" {
				r.waitDownload = true
				if i+1 < len(r.args) && !strings.HasPrefix(r.args[i+1], "-") {
					r.downloadPath = r.args[i+1]
				} else {
					i--
				}
				continue
			}
			if i+1 >= len(r.args) {
				return r, errors.New("wait options require values")
			}
			switch r.args[i] {
			case "--url", "-u":
				pattern := r.args[i+1]
				if pattern == "" || len(pattern) > 8192 {
					return r, errors.New("invalid URL pattern")
				}
				if strings.Contains(pattern, "*") {
					r.url = regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$")
				} else {
					r.url = regexp.MustCompile(regexp.QuoteMeta(pattern))
				}
			case "--timeout":
				ms, err := strconv.Atoi(r.args[i+1])
				if err != nil || ms < 1 || ms > 600000 {
					return r, errors.New("--timeout requires 1–600000 milliseconds")
				}
				r.timeout = time.Duration(ms) * time.Millisecond
			default:
				return r, errors.New("supported wait options are --url, --download and --timeout")
			}
		}
		valid = len(r.args) == 0 || (r.url != nil) != r.waitDownload
	case "tab":
		valid = true
		switch {
		case len(r.args) == 0:
			r.args = []string{"list"}
		case r.args[0] == "list":
			valid = len(r.args) == 1
		case r.args[0] == "new":
			for i := 1; i < len(r.args); i++ {
				if r.args[i] == "--label" {
					if i+1 >= len(r.args) || !safeID.MatchString(r.args[i+1]) || cliTabID.MatchString(r.args[i+1]) {
						return r, errors.New("invalid tab label")
					}
					r.label = r.args[i+1]
					r.args = append(r.args[:i], r.args[i+2:]...)
					break
				}
			}
			valid = len(r.args) <= 2
			if len(r.args) == 2 {
				if _, err := webURL(r.args[1]); err != nil {
					return r, err
				}
			}
		case r.args[0] == "close":
			valid = len(r.args) == 1 || len(r.args) == 2 && safeID.MatchString(r.args[1])
		default:
			valid = len(r.args) == 1 && safeID.MatchString(r.args[0])
		}
	case "handoff":
		valid = len(r.args) == 2 && r.args[0] == "--reason" && strings.TrimSpace(r.args[1]) != ""
	default:
		valid = false
	}
	if !valid {
		return r, errors.New("unsupported command or arguments; run agent-browser-broker --help")
	}
	return r, nil
}

var cliTabID = regexp.MustCompile(`^t[1-9][0-9]*$`)

type output struct {
	writer io.Writer
	json   bool
	data   any
}

func (o *output) result(data any) { o.data = data }

func (o *output) emit(err error) error {
	if !o.json {
		return err
	}
	body := map[string]any{"success": err == nil}
	if err != nil {
		body["error"] = err.Error()
	} else {
		if o.data == nil {
			o.data = map[string]any{}
		}
		body["data"] = o.data
	}
	return errors.Join(err, json.NewEncoder(o.writer).Encode(body))
}
