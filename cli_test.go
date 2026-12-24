package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompatibleOptions(t *testing.T) {
	snapshot, err := parse([]string{"--session", "script", "snapshot", "-i", "--json"})
	if err != nil || !snapshot.interactive || !snapshot.json || snapshot.id != "script" {
		t.Fatalf("snapshot options: %+v %v", snapshot, err)
	}
	for _, pattern := range []string{"**/dash*", "dash"} {
		wait, err := parse([]string{"wait", "--url", pattern, "--timeout", "2000"})
		if err != nil || !wait.url.MatchString("https://example.test/path/dashboard") {
			t.Fatalf("wait pattern: %+v %v", wait, err)
		}
	}
	wait, err := parse([]string{"wait", "--download", "./report.pdf", "--timeout", "2000"})
	if err != nil || !wait.waitDownload || wait.downloadPath != "./report.pdf" {
		t.Fatalf("download options: %+v %v", wait, err)
	}
	download, err := parse([]string{"download", "a", "./report.pdf", "--timeout", "2000", "--json"})
	if err != nil || download.timeout != 2*time.Second || len(download.args) != 2 || !download.json {
		t.Fatalf("explicit download options: %+v %v", download, err)
	}
}

func TestActionPolicyAppliesToDirectOperations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"default":"deny","allow":["snapshot","download"],"deny":["click"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"open", "https://example.test"}, {"download", "a", "report.pdf"}} {
		r, err := parse(append([]string{"--action-policy", path}, args...))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkActionPolicy(r); err == nil {
			t.Fatalf("policy allowed %v", args)
		}
	}
	r, err := parse([]string{"--action-policy", path, "snapshot", "-i"})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkActionPolicy(r); err != nil {
		t.Fatal(err)
	}
}

type failingFocus struct{ multiplexer }

func (failingFocus) focus(string, string, string) error { return os.ErrNotExist }

func TestFailedFocusDoesNotReserveBrowser(t *testing.T) {
	root := t.TempDir()
	s := &state{MuxTarget: "browser"}
	br := broker{root: root, id: "first", m: failingFocus{}}
	if err := br.focusPresentation(s, "client", "previous"); err == nil {
		t.Fatal("expected focus failure")
	}
	if s.Visible != nil {
		t.Fatal("failed focus left an in-memory reservation")
	}
	saved, err := readState(root)
	if err != nil || saved.Visible != nil {
		t.Fatalf("failed focus left persisted state: %v", err)
	}
}
