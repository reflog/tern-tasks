package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/stencil-hq/tern/sdk/go/tern"
	"github.com/stencil-hq/tern/sdk/go/tern/ui"
	"golang.org/x/term"
)

const (
	tick = 500 * time.Millisecond
	// maxLog is how much of the end of a log the viewer holds.
	maxLog = 512 << 10
	// emptyExit is how long the viewer stays up with no tasks to show.
	emptyExit = 2 * time.Second
	// dockLines and confirmLines are the rows the dock (with main's
	// padding) and the confirm strip take from the pane, rounded up.
	dockLines, confirmLines = 5, 4
)

// logTail follows the end of one task's log.
type logTail struct {
	name    string
	started time.Time // the run it follows; a rerun starts it over
	off     int64
	text    string
}

func (l *logTail) refresh(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	size := fi.Size()
	if size < l.off {
		l.off, l.text = 0, ""
	}
	if size == l.off {
		return
	}
	start := l.off
	if start == 0 && size > maxLog {
		start = size - maxLog
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	buf = buf[:n]
	if start > 0 && l.off == 0 {
		// Started mid-file: drop the partial first line.
		if i := strings.IndexByte(string(buf), '\n'); i >= 0 {
			buf, start = buf[i+1:], start+int64(i+1)
		}
	}
	// Hold back a rune cut by the end of the read until the rest arrives.
	for i := len(buf) - 1; i >= 0 && i >= len(buf)-utf8.UTFMax; i-- {
		if utf8.RuneStart(buf[i]) {
			if !utf8.FullRune(buf[i:]) {
				buf = buf[:i]
			}
			break
		}
	}
	l.off = start + int64(len(buf))
	l.text += string(buf)
	if len(l.text) > 2*maxLog {
		cut := len(l.text) - maxLog
		if i := strings.IndexByte(l.text[cut:], '\n'); i >= 0 {
			cut += i + 1
		}
		l.text = l.text[cut:]
	}
}

type viewer struct {
	mu      sync.Mutex
	s       store
	tasks   []task // the tasks shown, oldest first
	active  string
	hidden  map[string]time.Time // dismissed runs, by name and start
	log     logTail
	confirm bool
	notice  string
	empty   time.Time // when the list became empty; zero while it isn't
	rows    int       // the pane's height in cells
}

// logHeight bounds the log to the room main has above the dock: an ansi
// with a max height follows its tail until the user scrolls away from it,
// while main itself would only grow. An ansi line is a terminal row tall.
func (v *viewer) logHeight() ui.Extent {
	n := v.rows - dockLines
	if v.confirm {
		n -= confirmLines
	}
	return ui.Lines(float64(max(n, 3)))
}

// measure reads the pane's height; true when it changed.
func (v *viewer) measure() bool {
	_, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || rows == v.rows {
		return false
	}
	v.rows = rows
	return true
}

func (v *viewer) visible(t task) bool {
	at, ok := v.hidden[t.Name]
	return !ok || !at.Equal(t.Started)
}

func (v *viewer) find(name string) *task {
	i := slices.IndexFunc(v.tasks, func(t task) bool { return t.Name == name })
	if i < 0 {
		return nil
	}
	return &v.tasks[i]
}

// reload reads the tasks and the active log again; false when the viewer
// has had nothing to show for emptyExit.
func (v *viewer) reload() bool {
	all, _ := v.s.list()
	known := map[string]bool{}
	for _, t := range v.tasks {
		known[t.Name+"@"+t.Started.String()] = true
	}
	var shown []task
	var arrived *task
	for _, t := range all {
		if !v.visible(t) {
			continue
		}
		shown = append(shown, t)
		if !known[t.Name+"@"+t.Started.String()] {
			arrived = &shown[len(shown)-1]
		}
	}
	v.tasks = shown
	cur := v.find(v.active)
	switch {
	case cur == nil && len(shown) > 0:
		v.active = shown[len(shown)-1].Name
	case cur != nil && arrived != nil && !cur.live():
		// A new task takes over from a finished one.
		v.active = arrived.Name
	}
	if len(shown) == 0 {
		v.active = ""
		if v.empty.IsZero() {
			v.empty = time.Now()
		}
		return time.Since(v.empty) < emptyExit
	}
	v.empty = time.Time{}
	if t := v.find(v.active); t != nil {
		if v.log.name != t.Name || !v.log.started.Equal(t.Started) {
			v.log = logTail{name: t.Name, started: t.Started}
		}
		v.log.refresh(v.s.logPath(t.Name))
	}
	if v.confirm {
		if t := v.find(v.active); t == nil || !t.live() {
			v.confirm = false
		}
	}
	return true
}

func (v *viewer) move(delta int) {
	i := slices.IndexFunc(v.tasks, func(t task) bool { return t.Name == v.active })
	if i < 0 || len(v.tasks) == 0 {
		return
	}
	v.selectTask(v.tasks[(i+delta+len(v.tasks))%len(v.tasks)].Name)
}

func (v *viewer) selectTask(name string) {
	if v.find(name) != nil && name != v.active {
		v.active, v.confirm = name, false
		v.reload()
	}
}

// dismiss hides the active task's tab; its files stay for the agent.
func (v *viewer) dismiss() {
	t := v.find(v.active)
	if t == nil {
		return
	}
	if t.live() {
		v.notice = t.Name + " is still running: stop it first"
		return
	}
	v.hidden[t.Name] = t.Started
	v.reload()
}

// stopActive stops the active task in the background.
func (v *viewer) stopActive(rerender func()) {
	t := v.find(v.active)
	if t == nil || !t.live() {
		return
	}
	name := t.Name
	v.notice = "Stopping " + name
	go func() {
		err := stop(v.s, name, 10*time.Second)
		v.mu.Lock()
		if err != nil {
			v.notice = err.Error()
		}
		v.reload()
		v.mu.Unlock()
		rerender()
	}()
}

// key applies a key; false quits.
func (v *viewer) key(k tern.Key, rerender func()) bool {
	switch {
	case v.confirm && k.Is("enter"):
		v.confirm = false
		v.stopActive(rerender)
	case v.confirm && k.Is("escape"):
		v.confirm = false
	case k.Is("q"), k.Is("ctrl+c"):
		return false
	case k.Is("left"), k.Is("h"), k.Is("["), k.Is("shift+tab"):
		v.move(-1)
	case k.Is("right"), k.Is("l"), k.Is("]"), k.Is("tab"):
		v.move(1)
	case k.Is("x"):
		if t := v.find(v.active); t != nil && t.live() {
			v.confirm = true
		}
	case k.Is("d"):
		v.dismiss()
	case len(k.Text) == 1 && k.Text >= "1" && k.Text <= "9":
		if i := int(k.Text[0] - '1'); i < len(v.tasks) {
			v.selectTask(v.tasks[i].Name)
		}
	}
	return true
}

// look is a task's tone and the glyph its tab shows.
func look(t task) (ui.Tone, string) {
	switch {
	case t.live():
		return ui.ToneInfo, "●"
	case t.state == exited && t.code == 0:
		return ui.ToneSuccess, "✓"
	case t.state == exited:
		return ui.ToneError, "✗"
	default:
		return ui.ToneWarning, "?"
	}
}

func (v *viewer) page(on func(func()) func(), rerender func()) tern.View {
	if len(v.tasks) == 0 {
		return tern.View{Main: tern.Nodes{ui.Text{Common: ui.Common{Key: "none"},
			Spans: []ui.Span{{T: "No tasks", S: "muted"}}}}}
	}
	live := 0
	items := make([]ui.Tab, 0, len(v.tasks))
	for _, t := range v.tasks {
		if t.live() {
			live++
		}
		tone, glyph := look(t)
		label := []ui.Span{{T: glyph + " ", S: string(tone)}, {T: t.Name}}
		if t.live() {
			label = append(label, ui.Span{T: " " + clock(t.took()), S: "muted"})
		}
		items = append(items, ui.Tab{ID: t.Name, Label: ui.Spans(label...)})
	}
	t := v.find(v.active)
	// A screen surface's main region scrolls itself, so the log is all of
	// main and the tabs sit in the dock under it.
	var main tern.Nodes
	if t != nil {
		text := v.log.text
		if text == "" {
			text = "\x1b[2m(no output yet)\x1b[0m"
		}
		// Keyed by run, so switching tabs starts a fresh terminal.
		main = append(main, ui.Ansi{
			Common: ui.Common{Key: "log-" + t.Name + "-" + strconv.FormatInt(t.Started.UnixNano(), 36),
				Max: &ui.Bounds{H: v.logHeight()}},
			Text: text, Follow: true})
	}
	if v.notice != "" {
		main = append(main, ui.Toast{Common: ui.Common{Key: "notice"}, Text: v.notice, TTL: new(3000.0)})
	}
	tabs := ui.Tabs{
		Common: ui.Common{Key: "tabs", OnSelect: func(e *tern.Select) { on(func() { v.selectTask(e.Item) })() }},
		Active: v.active,
		Items:  items,
	}
	return tern.View{Main: main, Dock: v.dock(t, live, tabs, on, rerender)}
}

func (v *viewer) dock(t *task, live int, tabs ui.Tabs, on func(func()) func(), rerender func()) tern.Element {
	children := []tern.Element{tabs}
	if v.confirm && t != nil {
		children = append(children, ui.Card{
			Common: ui.Common{Key: "confirm", Tone: ui.ToneError},
			Head:   ui.T("Stop " + t.Name + "?"),
			Meta:   ui.T("SIGTERM to its process group, SIGKILL after 10 s."),
			End: ui.Row{Gap: ui.GapSM, Children: ui.Nodes(
				ui.Button{Common: ui.Common{Key: "cancel", OnClick: func(*tern.Action) { on(func() { v.confirm = false })() }},
					Text: "Cancel", Keys: []string{"esc"}, Variant: ui.ButtonQuiet},
				ui.Button{Common: ui.Common{Key: "yes", OnClick: func(*tern.Action) {
					on(func() { v.confirm = false; v.stopActive(rerender) })()
				}}, Text: "Stop", Keys: []string{"enter"}, Variant: ui.ButtonDanger},
			)},
		})
	}
	if t != nil {
		tone, _ := look(*t)
		took := clock(t.took())
		if t.live() && t.Timeout > 0 {
			took += " of " + clock(t.Timeout)
		}
		children = append(children, ui.Text{Common: ui.Common{Key: "status"}, Spans: []ui.Span{
			{T: t.status(), S: string(tone)},
			{T: " · " + took + " · ", S: "muted"},
			{T: t.Cmd, S: "mono"},
		}})
	}
	legend := [][2]string{{"←→", "tasks"}}
	if t != nil && t.live() {
		legend = append(legend, [2]string{"x", "stop"})
	} else if t != nil {
		legend = append(legend, [2]string{"d", "dismiss"})
	}
	legend = append(legend, [2]string{"q", "close"})
	spans := []ui.Span{{T: fmt.Sprintf("%d running · %d finished   ", live, len(v.tasks)-live), S: "muted"}}
	for i, kv := range legend {
		if i > 0 {
			spans = append(spans, ui.Span{T: "   "})
		}
		spans = append(spans, ui.Span{T: kv[0], S: "key"}, ui.Span{T: " " + kv[1], S: "muted"})
	}
	children = append(children, ui.Text{Common: ui.Common{Key: "legend"}, Spans: spans})
	return ui.Col{Common: ui.Common{Key: "dock"}, Gap: ui.GapSM, Children: children}
}

// view shows pane's tasks as tabs until none is left to show.
func view(pane string) error {
	v := &viewer{s: paneStore(pane), hidden: map[string]time.Time{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := tern.Connect(ctx, tern.Options{App: "tern-tasks"})
	if errors.Is(err, tern.ErrUnsupported) {
		return errors.New("the Tasks viewer needs Tern")
	}
	if err != nil {
		return err
	}
	defer s.Close()
	sf, err := s.Open(tern.SurfaceOptions{Mode: tern.Screen, Title: "Tasks", Font: tern.FontSans, Closable: true})
	if err != nil {
		return err
	}
	var render func()
	render = func() {
		v.mu.Lock()
		on := func(f func()) func() {
			return func() {
				v.mu.Lock()
				f()
				v.mu.Unlock()
				render()
			}
		}
		page := v.page(on, render)
		v.notice = ""
		v.mu.Unlock()
		_ = sf.Render(page)
	}
	v.mu.Lock()
	v.reload()
	v.measure()
	v.mu.Unlock()
	render()
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				v.mu.Lock()
				more := v.reload()
				v.measure()
				v.mu.Unlock()
				if !more {
					cancel()
					return
				}
				render()
			}
		}
	}()
	err = s.Run(ctx, func(in tern.Input) error {
		if _, ok := in.(*tern.Resize); ok {
			v.mu.Lock()
			changed := v.measure()
			v.mu.Unlock()
			if changed {
				render()
			}
			return nil
		}
		if k, ok := in.(tern.Key); ok {
			v.mu.Lock()
			more := v.key(k, render)
			v.mu.Unlock()
			if !more {
				return tern.ErrStop
			}
			render()
		}
		return nil
	})
	if err != nil && !errors.Is(err, tern.ErrStop) && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
