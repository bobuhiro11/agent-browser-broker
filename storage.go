package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
)

type state struct {
	MuxKind         string
	MuxSocket       string
	MuxTarget       string
	Namespace       string
	BrowserKey      string
	Endpoint        string
	Context         string
	NextRef         uint64
	Visible         *presentation
	DownloadStaging string `json:",omitempty"`
	Sessions        map[string]*session
	Parked          map[string]map[int]*session
	NextTab         map[string]int
}

type session struct {
	Tab              int
	Handle           int
	Label            string
	ResumeNavigation bool
	Target           string
	Agent            string
	Origin           string
	AppPath          string  `json:",omitempty"`
	AppDocument      float64 `json:",omitempty"`
	Auth             *authWait
	Document         float64
	Refs             map[string]string
}

type presentation struct {
	Owner  string
	Client string
	Back   string
}

func token() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func digest(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:4])
}

func privateDir(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	f, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !f.IsDir() || f.Mode().Perm() != 0700 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return fmt.Errorf("expected an owner-only directory at %s", path)
	}
	return nil
}

func privateFile(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 ||
		info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		f.Close()
		return nil, fmt.Errorf("expected an owner-only regular file at %s", path)
	}
	return f, nil
}

func locateStorage() (string, string, error) {
	account, err := user.Current()
	if err != nil {
		return "", "", err
	}
	return storageDirs(account.HomeDir)
}

func storageDirs(home string) (string, string, error) {
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", "", err
	}
	const name = "agent-browser-broker"
	root := filepath.Join(real, "."+name)
	run := fmt.Sprintf("/tmp/%s-%d-%s", name, os.Getuid(), digest(root))
	for _, path := range []string{root, run} {
		if err := privateDir(path); err != nil {
			return "", "", err
		}
	}
	return root, run, nil
}

func flock(f *os.File, flags int) error {
	for {
		err := syscall.Flock(int(f.Fd()), flags)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func lockFile(path string, flags int) (*os.File, error) {
	f, err := privateFile(path, syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err = flock(f, flags); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readState(root string) (*state, error) {
	s := &state{Sessions: map[string]*session{}}
	in, err := privateFile(filepath.Join(root, "state.json"), syscall.O_RDONLY)
	if err == nil {
		defer in.Close()
		if err := json.NewDecoder(in).Decode(s); err != nil || s.Sessions == nil {
			return nil, errors.New("invalid broker state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

func withState(root string, fn func(*state, *os.File) error) error {
	f, err := lockFile(filepath.Join(root, "lock"), syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := readState(root)
	if err != nil {
		return err
	}
	return fn(s, f)
}

func locked(root string, fn func(*state) error) error {
	return withState(root, func(s *state, _ *os.File) error { return fn(s) })
}

func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivate(path, data)
}

func writePrivate(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".agent-browser-broker-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
