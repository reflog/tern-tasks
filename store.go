package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// meta is what a task's NAME.json holds. run writes it before the
// supervisor starts; the supervisor rewrites it with the pids once the
// command runs.
type meta struct {
	Name    string    `json:"name"`
	Cmd     string    `json:"cmd"`
	Cwd     string    `json:"cwd"`
	Started time.Time `json:"started"`
	// SupPID is the supervisor's pid, 0 until it has started the command.
	SupPID int `json:"sup_pid,omitempty"`
	// PGID is the command's process group.
	PGID int `json:"pgid,omitempty"`
	// Timeout is how long the command may run before the supervisor stops
	// it; 0 means no limit.
	Timeout time.Duration `json:"timeout,omitempty"`
	// TimedOut is set when the supervisor stopped the command at Timeout.
	TimedOut bool `json:"timed_out,omitempty"`
}

type state int

const (
	starting state = iota
	running
	exited
	// lost: no exit status, and the supervisor is gone (killed, or the
	// machine restarted).
	lost
)

// startGrace is how long a task may go without a supervisor pid before it
// counts as lost.
const startGrace = 10 * time.Second

// stopGrace is how long a stopped task gets between SIGTERM and SIGKILL.
const stopGrace = 10 * time.Second

type task struct {
	meta
	state state
	code  int       // exit status, when exited
	ended time.Time // when it exited
}

func (t task) live() bool { return t.state == starting || t.state == running }

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid task name %q: use letters, digits, '.', '_' and '-'", name)
	}
	return nil
}

// stateRoot holds one directory per Tern pane that started tasks.
func stateRoot() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "tern-tasks")
}

// store is the task directory of one pane.
type store struct{ dir string }

func paneStore(pane string) store { return store{filepath.Join(stateRoot(), pane)} }

func (s store) metaPath(name string) string { return filepath.Join(s.dir, name+".json") }
func (s store) logPath(name string) string  { return filepath.Join(s.dir, name+".log") }
func (s store) rcPath(name string) string   { return filepath.Join(s.dir, name+".rc") }

func (s store) readMeta(name string) (meta, error) {
	var m meta
	b, err := os.ReadFile(s.metaPath(name))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// rc is the task's exit status and when it was written, if it exited.
func (s store) rc(name string) (int, time.Time, bool) {
	p := s.rcPath(name)
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, time.Time{}, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, time.Time{}, false
	}
	var at time.Time
	if fi, err := os.Stat(p); err == nil {
		at = fi.ModTime()
	}
	return code, at, true
}

func (s store) load(name string) (task, error) {
	m, err := s.readMeta(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return task{}, fmt.Errorf("no task %q", name)
		}
		return task{}, err
	}
	t := task{meta: m}
	if code, at, ok := s.rc(name); ok {
		t.state, t.code, t.ended = exited, code, at
		return t, nil
	}
	switch {
	case m.SupPID == 0 && time.Since(m.Started) < startGrace:
		t.state = starting
	case m.SupPID != 0 && alive(m.SupPID):
		t.state = running
	default:
		// The supervisor writes the status before it exits: look again,
		// in case it finished between the first look and the pid check.
		if code, at, ok := s.rc(name); ok {
			t.state, t.code, t.ended = exited, code, at
		} else {
			t.state = lost
		}
	}
	return t, nil
}

// list is every task of the store, oldest first.
func (s store) list() ([]task, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var tasks []task
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || checkName(name) != nil {
			continue
		}
		if t, err := s.load(name); err == nil {
			tasks = append(tasks, t)
		}
	}
	slices.SortFunc(tasks, func(a, b task) int { return a.Started.Compare(b.Started) })
	return tasks, nil
}

func (s store) remove(name string) error {
	var errs []error
	for _, p := range []string{s.metaPath(name), s.logPath(name), s.rcPath(name)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// writeFile replaces path atomically, so readers never see half a file.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// lockDir takes an exclusive lock on the store, for check-then-create
// sequences that concurrent callers must not interleave.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// stop sends SIGTERM to the task's process group, then SIGKILL after grace,
// and waits for the supervisor to record the exit.
func stop(s store, name string, grace time.Duration) error {
	t, err := s.load(name)
	if err != nil {
		return err
	}
	if !t.live() {
		return nil
	}
	if t.PGID == 0 {
		return fmt.Errorf("task %q has not started its command yet", name)
	}
	if err := syscall.Kill(-t.PGID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if waitExit(s, name, grace) {
		return nil
	}
	if err := syscall.Kill(-t.PGID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if waitExit(s, name, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("task %q did not exit", name)
}

func waitExit(s store, name string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if t, err := s.load(name); err != nil || !t.live() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// clock is an elapsed time: 0:07, 4:05 or 1:02:09.
func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// took is how long a task ran, or has run so far.
func (t task) took() time.Duration {
	if t.state == exited && !t.ended.IsZero() {
		return t.ended.Sub(t.Started)
	}
	return time.Since(t.Started)
}

func (t task) status() string {
	switch t.state {
	case starting:
		return "starting"
	case running:
		return "running"
	case exited:
		if t.TimedOut {
			return "timed out"
		}
		return "exited " + strconv.Itoa(t.code)
	default:
		return "lost"
	}
}
