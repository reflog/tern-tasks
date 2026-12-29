package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

func ownerPane() (string, error) {
	pane := os.Getenv("TERN_PANE")
	if pane == "" {
		return "", errors.New("TERN_PANE is not set: run this inside a Tern pane")
	}
	return pane, nil
}

func devNull() (*os.File, error) { return os.OpenFile(os.DevNull, os.O_RDWR, 0) }

// runTask starts cmd as task name of the calling pane, detached from the
// caller, opens the pane's Tasks viewer if it isn't open, and prints the
// task's log path. A positive timeout stops the task once it has run that
// long.
func runTask(name, cmd string, timeout time.Duration) error {
	pane, err := ownerPane()
	if err != nil {
		return err
	}
	s := paneStore(pane)
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	unlock, err := lockDir(s.dir)
	if err != nil {
		return err
	}
	defer unlock()

	if t, err := s.load(name); err == nil && t.live() {
		return fmt.Errorf("task %q is still running; stop it or pick another name", name)
	}
	if err := s.remove(name); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := writeJSON(s.metaPath(name), meta{Name: name, Cmd: cmd, Cwd: cwd, Started: time.Now(), Timeout: timeout}); err != nil {
		return err
	}
	// The log exists from the start, so the caller can read it at once.
	if err := os.WriteFile(s.logPath(name), nil, 0o644); err != nil {
		return err
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	null, err := devNull()
	if err != nil {
		return err
	}
	defer null.Close()
	sup := exec.Command(self, "_supervise", s.dir, name)
	sup.Stdin, sup.Stdout, sup.Stderr = null, null, null
	// A session of its own: the task outlives the shell and the tool call
	// that started it, and their signals don't reach it.
	sup.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sup.Start(); err != nil {
		return err
	}
	_ = sup.Process.Release()

	if err := ensureViewer(pane, s, self, cwd); err != nil {
		fmt.Fprintln(os.Stderr, "tern-tasks: the Tasks pane did not open:", err)
	}
	fmt.Println(s.logPath(name))
	return nil
}

// supervise runs task name's command with its output in the log, and
// writes its exit status when it ends. Past its timeout it stops the
// command's process group the way stop does.
func supervise(dir, name string) error {
	s := store{dir}
	m, err := s.readMeta(name)
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(s.logPath(name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	null, err := devNull()
	if err != nil {
		return err
	}
	defer null.Close()

	c := exec.Command("bash", "-c", m.Cmd)
	c.Dir = m.Cwd
	c.Stdin, c.Stdout, c.Stderr = null, logf, logf
	// Its own process group, so stop reaches every process it starts.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		fmt.Fprintln(logf, "tern-tasks:", err)
		return writeFile(s.rcPath(name), []byte("127\n"))
	}
	m.SupPID, m.PGID = os.Getpid(), c.Process.Pid
	if err := writeJSON(s.metaPath(name), m); err != nil {
		fmt.Fprintln(logf, "tern-tasks:", err)
	}
	var timedOut atomic.Bool
	done := make(chan struct{})
	if m.Timeout > 0 {
		pgid := c.Process.Pid
		timer := time.AfterFunc(m.Timeout, func() {
			timedOut.Store(true)
			fmt.Fprintf(logf, "\ntern-tasks: timed out after %s, stopping\n", m.Timeout)
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(stopGrace):
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		})
		defer timer.Stop()
	}
	_ = c.Wait()
	close(done)
	if timedOut.Load() {
		m.TimedOut = true
		if err := writeJSON(s.metaPath(name), m); err != nil {
			fmt.Fprintln(logf, "tern-tasks:", err)
		}
	}
	code := 1
	if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			code = 128 + int(ws.Signal())
		} else {
			code = ws.ExitStatus()
		}
	}
	return writeFile(s.rcPath(name), []byte(strconv.Itoa(code)+"\n"))
}

// ensureViewer opens the pane's Tasks viewer beside it, unless the one it
// opened before still runs.
func ensureViewer(pane string, s store, self, cwd string) error {
	vf := filepath.Join(s.dir, ".viewer")
	var v struct {
		Block json.Number `json:"block"`
	}
	if b, err := os.ReadFile(vf); err == nil && json.Unmarshal(b, &v) == nil && v.Block != "" {
		if live, err := blockLive(v.Block.String()); err != nil || live {
			return err
		}
	}
	out, err := exec.Command("tern", "split", pane, "right", "--json", "--cwd", cwd, "--", self, "view", pane).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return errors.New(string(bytes.TrimSpace(ee.Stderr)))
		}
		return err
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return fmt.Errorf("tern split printed %q: %w", out, err)
	}
	return writeJSON(vf, v)
}

// blockLive reports whether Tern still has block id with its program
// running.
func blockLive(id string) (bool, error) {
	out, err := exec.Command("tern", "ls", "--json").Output()
	if err != nil {
		return false, fmt.Errorf("tern ls: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return false, err
	}
	return findBlock(tree, id), nil
}

// findBlock looks for a block object (one with "cols") whose id is id and
// whose program has not exited, anywhere in tern ls's tree.
func findBlock(v any, id string) bool {
	switch v := v.(type) {
	case map[string]any:
		if n, ok := v["id"].(json.Number); ok && n.String() == id {
			if _, isBlock := v["cols"]; isBlock {
				return v["exited"] == nil
			}
		}
		for _, c := range v {
			if findBlock(c, id) {
				return true
			}
		}
	case []any:
		for _, c := range v {
			if findBlock(c, id) {
				return true
			}
		}
	}
	return false
}
