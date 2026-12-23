package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

type actionPolicy struct {
	Default              string
	Allow, Deny, Confirm []string
}

func checkActionPolicy(r request) error {
	var action string
	switch r.cmd {
	case "open":
		action = "navigate"
	case "click", "fill", "snapshot", "screenshot", "download", "close":
		action = r.cmd
	case "wait":
		if r.url == nil && !r.waitDownload {
			return nil
		}
		action = "waitforurl"
		if r.waitDownload {
			action = "waitfordownload"
		}
	case "tab":
		switch r.args[0] {
		case "list", "new", "close":
			action = "tab_" + r.args[0]
		default:
			action = "tab_switch"
		}
	default:
		return nil
	}
	if os.Getenv("AGENT_BROWSER_ALLOWED_DOMAINS") != "" {
		return errors.New("Agent Browser domain policies require its standalone browser")
	}
	var policy actionPolicy
	path := r.policyPath
	if path == "" {
		path = os.Getenv("AGENT_BROWSER_BROKER_ACTION_POLICY")
	}
	if path == "" {
		path = os.Getenv("AGENT_BROWSER_ACTION_POLICY")
	}
	if path == "" {
		path = os.Getenv("AGENT_BROWSER_POLICY")
	}
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("read action policy: %w", err)
		}
		defer f.Close()
		d := json.NewDecoder(io.LimitReader(f, 1<<20))
		d.DisallowUnknownFields()
		if d.Decode(&policy) != nil || d.Decode(new(any)) != io.EOF {
			return errors.New("invalid action policy")
		}
		if policy.Default != "" && !strings.EqualFold(policy.Default, "allow") && !strings.EqualFold(policy.Default, "deny") {
			return errors.New("action policy default must be allow or deny")
		}
	}
	confirm := r.confirmActions
	if confirm == "" {
		confirm = os.Getenv("AGENT_BROWSER_BROKER_CONFIRM_ACTIONS")
	}
	upstreamConfirm := os.Getenv("AGENT_BROWSER_CONFIRM_ACTIONS")
	if upstreamConfirm != "" {
		confirm += "," + upstreamConfirm
	}
	actions := []string{action}
	if action == "tab_new" && len(r.args) == 2 {
		actions = append(actions, "navigate")
	}
	if action == "waitfordownload" {
		actions = append(actions, "download")
	}
	if action == "download" {
		actions = append(actions, "click")
	}
	for _, action := range actions {
		isDefaultDeny := strings.EqualFold(policy.Default, "deny") || policy.Default == "" && len(policy.Allow) > 0
		if slices.Contains(policy.Deny, action) {
			return fmt.Errorf("action %s is denied by policy", action)
		}
		if slices.Contains(policy.Confirm, action) || slices.ContainsFunc(strings.Split(confirm, ","), func(value string) bool {
			return strings.EqualFold(strings.TrimSpace(value), action)
		}) {
			return fmt.Errorf("action %s requires human approval; use handoff for manual interaction", action)
		}
		if isDefaultDeny && !slices.Contains(policy.Allow, action) {
			return fmt.Errorf("action %s is denied by the default policy", action)
		}
	}
	return nil
}
