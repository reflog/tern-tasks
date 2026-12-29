// Command tern-tasks runs background commands for an agent in a Tern pane
// and shows them in one Tasks pane beside it, a tab per task.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

const usage = `usage:
  tern-tasks run [--timeout DURATION] NAME COMMAND
                                  start COMMAND (a bash string) as task NAME; prints its log path.
                                  With --timeout it is stopped once it has run DURATION (SIGTERM,
                                  SIGKILL after 10 s) and its status shows "timed out"
  tern-tasks wait [--timeout DURATION] NAME
                                  wait for NAME to exit (DURATION like 600s or 10m); exits with
                                  its status, 124 on timeout, 125 when the task was lost
  tern-tasks stop NAME            SIGTERM its process group, SIGKILL after 10 s
  tern-tasks rm [-f] NAME         delete NAME's files and tab (-f stops it first)
  tern-tasks log NAME             print NAME's log path
  tern-tasks ls                   list this pane's tasks

Tasks belong to the Tern pane in $TERN_PANE. Files live in
${XDG_STATE_HOME:-~/.local/state}/tern-tasks/<pane>/: NAME.log (output),
NAME.rc (exit status), NAME.json.
`

func main() {
	code, err := dispatch(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "tern-tasks:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

var errUsage = errors.New("bad arguments")

func dispatch(args []string) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2, nil
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	timeout := fs.Duration("timeout", 0, "")
	force := fs.Bool("f", false, "")
	if cmd != "_supervise" && cmd != "view" {
		if err := fs.Parse(args); err != nil {
			return 2, nil
		}
		args = fs.Args()
	}
	need := func(n int) error {
		if len(args) != n {
			fmt.Fprint(os.Stderr, usage)
			return errUsage
		}
		return nil
	}
	switch cmd {
	case "run":
		if err := need(2); err != nil {
			return 2, err
		}
		if *force {
			fmt.Fprint(os.Stderr, usage)
			return 2, errUsage
		}
		if *timeout < 0 {
			return 2, fmt.Errorf("negative --timeout %s", *timeout)
		}
		if err := checkName(args[0]); err != nil {
			return 2, err
		}
		return 0, runTask(args[0], args[1], *timeout)
	case "_supervise":
		if err := need(2); err != nil {
			return 2, err
		}
		return 0, supervise(args[0], args[1])
	case "view":
		if err := need(1); err != nil {
			return 2, err
		}
		return 0, view(args[0])
	case "wait":
		if err := need(1); err != nil {
			return 2, err
		}
		return wait(args[0], *timeout)
	case "stop":
		if err := need(1); err != nil {
			return 2, err
		}
		s, err := callerStore()
		if err != nil {
			return 1, err
		}
		if err := stop(s, args[0], stopGrace); err != nil {
			return 1, err
		}
		t, err := s.load(args[0])
		if err != nil {
			return 1, err
		}
		fmt.Printf("%s %s\n", t.Name, t.status())
		return 0, nil
	case "rm":
		if err := need(1); err != nil {
			return 2, err
		}
		s, err := callerStore()
		if err != nil {
			return 1, err
		}
		t, err := s.load(args[0])
		if err != nil {
			return 1, err
		}
		if t.live() {
			if !*force {
				return 1, fmt.Errorf("task %q is still running: stop it, or rm -f", t.Name)
			}
			if err := stop(s, t.Name, stopGrace); err != nil {
				return 1, err
			}
		}
		return 0, s.remove(t.Name)
	case "log":
		if err := need(1); err != nil {
			return 2, err
		}
		s, err := callerStore()
		if err != nil {
			return 1, err
		}
		if _, err := s.load(args[0]); err != nil {
			return 1, err
		}
		fmt.Println(s.logPath(args[0]))
		return 0, nil
	case "ls":
		if err := need(0); err != nil {
			return 2, err
		}
		s, err := callerStore()
		if err != nil {
			return 1, err
		}
		return 0, list(s)
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0, nil
	}
	fmt.Fprint(os.Stderr, usage)
	return 2, fmt.Errorf("unknown command %q", cmd)
}

func callerStore() (store, error) {
	pane, err := ownerPane()
	if err != nil {
		return store{}, err
	}
	return paneStore(pane), nil
}

// wait polls until the task exits and returns its status.
func wait(name string, timeout time.Duration) (int, error) {
	s, err := callerStore()
	if err != nil {
		return 1, err
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		t, err := s.load(name)
		if err != nil {
			return 1, err
		}
		switch t.state {
		case exited:
			if t.TimedOut {
				fmt.Printf("%s timed out after %s (exit %d)\n", t.Name, clock(t.took()), t.code)
			} else {
				fmt.Printf("%s exited %d after %s\n", t.Name, t.code, clock(t.took()))
			}
			return t.code, nil
		case lost:
			fmt.Printf("%s was lost: its supervisor is gone and it left no exit status\n", t.Name)
			return 125, nil
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			fmt.Printf("%s still running after %s\n", t.Name, clock(t.took()))
			return 124, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func list(s store) error {
	tasks, err := s.list()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATUS\tTIME\tCOMMAND")
	for _, t := range tasks {
		cmd := strings.ReplaceAll(t.Cmd, "\n", " ")
		if len(cmd) > 60 {
			cmd = cmd[:57] + "..."
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.Name, t.status(), clock(t.took()), cmd)
	}
	return w.Flush()
}
