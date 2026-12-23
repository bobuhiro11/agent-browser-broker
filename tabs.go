package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

func ownedTabs(s *state, id string) []*session {
	tabs := make([]*session, 0, len(s.Parked[id])+1)
	if tab := s.Sessions[id]; tab != nil {
		tabs = append(tabs, tab)
	}
	for _, tab := range s.Parked[id] {
		tabs = append(tabs, tab)
	}
	sort.Slice(tabs, func(i, j int) bool { return tabs[i].Handle < tabs[j].Handle })
	return tabs
}

func (br broker) numberTab(s *state, tab *session) {
	if tab.Handle != 0 {
		return
	}
	if s.NextTab == nil {
		s.NextTab = map[string]int{}
	}
	s.NextTab[br.id]++
	tab.Handle = s.NextTab[br.id]
}

func (br broker) selectTab(s *state, tab *session) {
	if s.Parked == nil {
		s.Parked = map[string]map[int]*session{}
	}
	if s.Parked[br.id] == nil {
		s.Parked[br.id] = map[int]*session{}
	}
	if current := s.Sessions[br.id]; current != nil && current != tab {
		s.Parked[br.id][current.Tab] = current
	}
	delete(s.Parked[br.id], tab.Tab)
	s.Sessions[br.id] = tab
}

type tabResult struct {
	TabID  string `json:"tabId"`
	Target string `json:"targetId"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	Label  string `json:"label,omitempty"`
	Active bool   `json:"active"`
}

func tabOutput(s *state, id string, x *session, t tab) tabResult {
	return tabResult{fmt.Sprintf("t%d", x.Handle), x.Target, safePageURL(t.URL), t.Title, x.Label, s.Sessions[id] == x}
}

func (br broker) listTabs(s *state, v browserView) error {
	rows := []tabResult{}
	for _, x := range ownedTabs(s, br.id) {
		if t, err := assigned(v, x); err == nil {
			rows = append(rows, tabOutput(s, br.id, x, t))
		}
	}
	if br.output.json {
		br.output.result(map[string]any{"tabs": rows})
		return nil
	}
	for _, t := range rows {
		marker := " "
		if t.Active {
			marker = "*"
		}
		fmt.Fprintf(br.out, "%s %s %s %s\n", marker, t.TabID, printable(t.Label), printable(t.URL))
	}
	return nil
}

func (br broker) closeTab(s *state, v browserView, x *session) error {
	if _, exists := findTab(v, x.Tab); exists {
		if _, err := assigned(v, x); err != nil && x.Target != "" {
			return err
		}
		if _, err := br.b.view(s.BrowserKey, "close-tab", map[string]any{"tab": x.Tab}); err != nil {
			return err
		}
	}
	if err := br.browserIO(s, syscall.LOCK_SH, func() error { return br.b.stopAgent(x) }); err != nil {
		return err
	}
	if s.Sessions[br.id] == x {
		delete(s.Sessions, br.id)
		if rest := ownedTabs(s, br.id); len(rest) > 0 {
			br.selectTab(s, rest[0])
		}
	} else {
		delete(s.Parked[br.id], x.Tab)
	}
	br.output.result(map[string]any{"tabId": fmt.Sprintf("t%d", x.Handle)})
	return br.save(s)
}

func (br broker) tabCommand(ctx context.Context, s *state, v browserView, r request) error {
	if r.args[0] == "list" {
		return br.listTabs(s, v)
	}
	visible, err := br.m.isVisible(s.MuxTarget)
	if err != nil {
		return err
	}
	if s.Visible != nil || visible {
		return errVisible
	}
	switch r.args[0] {
	case "new":
		for _, tab := range ownedTabs(s, br.id) {
			if r.label != "" && tab.Label == r.label {
				return errors.New("tab label is already in use")
			}
		}
		x, t, err := br.allocate(ctx, s)
		if err != nil {
			return err
		}
		x.Label = r.label
		if err := br.save(s); err != nil {
			return err
		}
		if len(r.args) == 2 {
			if err := br.open(ctx, s, x, t, r.args[1], r.timeout); err != nil {
				return err
			}
		}
		view, err := br.b.view(s.BrowserKey, "state", nil)
		if err != nil {
			return err
		}
		t, err = assigned(view, x)
		if err != nil {
			return err
		}
		result := tabOutput(s, br.id, x, t)
		br.output.result(result)
		if !br.output.json {
			fmt.Fprintln(br.out, result.TabID)
		}
		return nil
	}
	closing := r.args[0] == "close"
	x := s.Sessions[br.id]
	if !closing || len(r.args) == 2 {
		value := r.args[len(r.args)-1]
		handle, _ := strconv.Atoi(value[1:])
		x = nil
		for _, candidate := range ownedTabs(s, br.id) {
			if candidate.Handle == handle && handle > 0 || candidate.Label != "" && candidate.Label == value || candidate.Target != "" && strings.EqualFold(candidate.Target, value) {
				x = candidate
				break
			}
		}
	}
	if x == nil {
		return errors.New("tab is not owned by this session")
	}
	if closing {
		return br.closeTab(s, v, x)
	}
	t, err := assigned(v, x)
	if err != nil {
		return err
	}
	br.selectTab(s, x)
	br.output.result(tabOutput(s, br.id, x, t))
	return br.save(s)
}
