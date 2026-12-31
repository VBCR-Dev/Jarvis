package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// runGoTest runs a `go test -json` step and turns its events back into the
// text `go test` prints for a list of packages: one line for a package that
// passed, the output of what failed.
//
// The plain command prints a package's line only once every package before it
// is done, and only after its own work on that package is over, so a run that
// stalls says nothing about where. Here every package reports as it ends, a
// step that has been quiet for s.beat says what is running, and a step that
// does not pass names every package and test that started and never finished,
// every package that never started, and what processes were still there.
//
// The packages are listed first, so that one which never starts (its build
// hung) can be named, and so that a run which exits 0 without a result for
// every one of them is not a pass.
func runGoTest(ctx context.Context, s testStep, w io.Writer) error {
	packages, err := listPackages(ctx, s, w)
	if err != nil {
		return err
	}
	log := newGoTestLog(w, packages)
	stopBeat := log.startBeat(s.beat)
	defer stopBeat()

	cmd := newCommand(ctx, s.env, s.dir, s.name, s.args...)
	events := &eventWriter{log: log}
	cmd.Stdout, cmd.Stderr = events, log
	err = runTree(ctx, cmd, log, func(tree *processTree) {
		// Before anything is stopped: afterwards the events describe the stop.
		log.unfinished()
		log.processes(tree)
	})
	events.flush()
	if err != nil {
		log.unfinished()
		return err
	}
	return log.complete()
}

// listPackages resolves a go test step's package patterns to import paths.
func listPackages(ctx context.Context, s testStep, w io.Writer) ([]string, error) {
	args := []string{"list"}
	for _, arg := range s.args[1:] {
		if !strings.HasPrefix(arg, "-") {
			args = append(args, arg)
		}
	}
	cmd := newCommand(ctx, s.env, s.dir, s.name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, w
	if err := runTree(ctx, cmd, w, nil); err != nil {
		return nil, fmt.Errorf("list the packages to test: %w", err)
	}
	packages := strings.Fields(out.String())
	if len(packages) == 0 {
		return nil, fmt.Errorf("%s %s named no packages", s.name, strings.Join(args, " "))
	}
	return packages, nil
}

// goTestEvent is a line of `go test -json`: a test event, or with ImportPath
// the build output of a package.
type goTestEvent struct {
	Action  string
	Package string
	Test    string
	Output  string
}

// goTestLog follows the events of one run. Its methods may be called at once.
type goTestLog struct {
	mu       sync.Mutex
	w        io.Writer
	begin    time.Time
	last     time.Time // when something was last written
	packages map[string]*packageRun
	order    []string // as listed, then any that were not
	lost     []string // tests without a result, of packages that have failed
	reported bool
}

type packageRun struct {
	started, ended time.Time
	failed         bool
	saidOK         bool // the test binary passed; go test may not be done with it
	done           int  // tests that ended
	out            heldOutput
	tests          map[string]*testRun
}

type testRun struct {
	started time.Time
	paused  bool // waiting for its turn to run in parallel
	out     heldOutput
}

func newGoTestLog(w io.Writer, packages []string) *goTestLog {
	now := time.Now()
	l := &goTestLog{w: w, begin: now, last: now, packages: map[string]*packageRun{}}
	for _, name := range packages {
		l.pkg(name)
	}
	return l
}

func (l *goTestLog) pkg(name string) *packageRun {
	p, ok := l.packages[name]
	if !ok {
		p = &packageRun{tests: map[string]*testRun{}}
		l.packages[name] = p
		l.order = append(l.order, name)
	}
	return p
}

// Write passes text that is not an event through, such as go's own messages.
func (l *goTestLog) Write(text []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.print(string(text))
	return len(text), nil
}

func (l *goTestLog) print(text string) {
	if text != "" {
		l.last = time.Now()
		_, _ = io.WriteString(l.w, text)
	}
}

func (l *goTestLog) printf(format string, args ...any) { l.print(fmt.Sprintf(format, args...)) }

func (l *goTestLog) event(e goTestEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.Action == "build-output" {
		l.print(e.Output)
		return
	}
	if e.Package == "" || l.reported {
		return // reported: these describe the stop, not the run
	}
	p := l.pkg(e.Package)
	if e.Test != "" {
		l.testEvent(p, e)
		return
	}
	switch e.Action {
	case "start":
		p.started = time.Now()
	case "output":
		// The lines a passing package is reported by. The rest is shown only
		// if the package fails.
		if strings.HasPrefix(e.Output, "ok  \t"+e.Package+"\t") || strings.HasPrefix(e.Output, "?   \t"+e.Package+"\t") {
			p.saidOK = true
			l.print(e.Output)
			return
		}
		p.out.add(e.Output)
	case "pass", "skip":
		p.ended = time.Now()
		p.out, p.tests = heldOutput{}, nil
	case "fail":
		p.ended, p.failed = time.Now(), true
		l.print(l.heldByTests(p))
		l.print(p.out.text())
		if names := testNames(p, func(*testRun) bool { return true }); len(names) > 0 {
			l.lost = append(l.lost, fmt.Sprintf("%s: failed with no result for %s", e.Package, strings.Join(names, ", ")))
		}
		p.out, p.tests = heldOutput{}, nil
	}
}

func (l *goTestLog) testEvent(p *packageRun, e goTestEvent) {
	t := p.tests[e.Test]
	if t == nil {
		if e.Action != "run" {
			p.out.add(e.Output) // after the test's own end
			return
		}
		if p.tests == nil {
			p.tests = map[string]*testRun{}
		}
		t = &testRun{started: time.Now()}
		p.tests[e.Test] = t
	}
	switch e.Action {
	case "output":
		if !isTestFrame(e.Output) {
			t.out.add(e.Output)
		}
	case "pause":
		t.paused = true
	case "cont":
		t.paused = false
	case "fail":
		l.print(t.out.text())
		fallthrough
	case "pass", "skip":
		delete(p.tests, e.Test)
		p.done++
	}
}

// isTestFrame reports a line -json adds to a test's output and plain `go test`
// does not print.
func isTestFrame(line string) bool {
	for _, frame := range []string{"=== RUN ", "=== PAUSE ", "=== CONT ", "=== NAME "} {
		if strings.HasPrefix(line, frame) {
			return true
		}
	}
	return false
}

// heldByTests is what the package's unfinished tests have written, oldest
// test first. It holds the reason when a panic or go test's own -timeout ended
// the package.
func (l *goTestLog) heldByTests(p *packageRun) string {
	var b strings.Builder
	for _, name := range byAge(p) {
		b.WriteString(p.tests[name].out.text())
	}
	return b.String()
}

// byAge returns the names of the package's unfinished tests, oldest first.
func byAge(p *packageRun) []string {
	names := make([]string, 0, len(p.tests))
	for name := range p.tests {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(p.tests[a].started.Compare(p.tests[b].started), cmp.Compare(a, b))
	})
	return names
}

// testNames returns the unfinished tests that keep accepts, each with how long
// ago it started.
func testNames(p *packageRun, keep func(*testRun) bool) []string {
	var names []string
	for _, name := range byAge(p) {
		if t := p.tests[name]; keep(t) {
			names = append(names, fmt.Sprintf("%s (%s)", name, since(t.started)))
		}
	}
	return names
}

func since(t time.Time) time.Duration { return time.Since(t).Round(time.Second) }

// unfinished names everything without a result, once: the first report is the
// one made while it was still true.
func (l *goTestLog) unfinished() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reported {
		return
	}
	l.reported = true
	lines := slices.Clone(l.lost)
	var waiting []string
	for _, name := range l.order {
		p := l.packages[name]
		switch {
		case !p.ended.IsZero():
		case p.started.IsZero():
			waiting = append(waiting, name)
		case p.saidOK:
			lines = append(lines, fmt.Sprintf("%s: started %s ago; its tests passed, but go test never finished with the package", name, since(p.started)))
		default:
			line := fmt.Sprintf("%s: started %s ago, %d tests done", name, since(p.started), p.done)
			if running := testNames(p, func(t *testRun) bool { return !t.paused }); len(running) > 0 {
				line += "; running: " + strings.Join(running, ", ")
			}
			if paused := testNames(p, func(t *testRun) bool { return t.paused }); len(paused) > 0 {
				line += "; waiting to run in parallel: " + strings.Join(paused, ", ")
			}
			if len(p.tests) == 0 {
				line += "; no test was running"
			}
			l.print(l.heldByTests(p))
			l.print(p.out.text())
			lines = append(lines, line)
		}
	}
	if len(waiting) > 0 {
		lines = append(lines, "never started (still building, or waiting for a package before them): "+strings.Join(waiting, ", "))
	}
	if len(lines) > 0 {
		l.printf("dev: started and never finished, after %s:\ndev:   %s\n", since(l.begin), strings.Join(lines, "\ndev:   "))
	}
}

// processes lists the processes of the step that is about to be stopped.
func (l *goTestLog) processes(tree *processTree) {
	list, err := tree.processes()
	if err != nil {
		list = "could not list them: " + err.Error()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.printf("dev: processes at that moment:\ndev:   %s\n", strings.ReplaceAll(strings.TrimSpace(list), "\n", "\ndev:   "))
}

// complete refuses a run that exited 0 without a result for every package, or
// with one that failed.
func (l *goTestLog) complete() error {
	l.mu.Lock()
	var missing, failed []string
	for _, name := range l.order {
		if p := l.packages[name]; p.ended.IsZero() {
			missing = append(missing, name)
		} else if p.failed {
			failed = append(failed, name)
		}
	}
	l.mu.Unlock()
	if len(failed) > 0 {
		return errors.New("go test exited 0 although it reported a failure of " + strings.Join(failed, ", "))
	}
	if len(missing) == 0 {
		return nil
	}
	l.unfinished()
	return errors.New("go test exited 0 without a result for " + strings.Join(missing, ", "))
}

// startBeat has the log say what is running whenever nothing has been written
// for interval, until the returned function is called.
func (l *goTestLog) startBeat(interval time.Duration) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(max(interval/4, time.Millisecond))
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				l.beat(interval)
			}
		}
	})
	return func() { close(done); wg.Wait() }
}

func (l *goTestLog) beat(interval time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reported || time.Since(l.last) < interval {
		return
	}
	var running []string
	ended, waiting := 0, 0
	for _, name := range l.order {
		p := l.packages[name]
		switch {
		case !p.ended.IsZero():
			ended++
		case p.started.IsZero():
			waiting++
		case p.saidOK:
			running = append(running, name+" (its tests passed; go test is not done with it)")
		default:
			// The longest running test is the one that says where time goes.
			detail := fmt.Sprintf("%d tests done", p.done)
			if tests := testNames(p, func(t *testRun) bool { return !t.paused }); len(tests) > 0 {
				detail += ", longest running " + tests[0]
			}
			running = append(running, name+" ("+detail+")")
		}
	}
	if len(running) == 0 {
		running = []string{"no package"}
	}
	l.printf("dev: after %s, running: %s; %d packages done, %d not started\n", since(l.begin), strings.Join(running, ", "), ended, waiting)
}

// eventWriter splits `go test -json` output into events. A line that is not
// one is passed through as it is.
type eventWriter struct {
	log *goTestLog
	mu  sync.Mutex // a command left behind may still be writing at the flush
	buf []byte
}

// maxEvent bounds a held line. go writes a test's output in far smaller pieces.
const maxEvent = 4 << 20

func (w *eventWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.line(w.buf[:i+1])
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxEvent {
		w.rest()
	}
	return len(p), nil
}

func (w *eventWriter) line(line []byte) {
	var e goTestEvent
	if json.Unmarshal(line, &e) != nil || e.Action == "" {
		_, _ = w.log.Write(line)
		return
	}
	w.log.event(e)
}

// flush handles a last line that had no newline.
func (w *eventWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rest()
}

func (w *eventWriter) rest() {
	if len(w.buf) > 0 {
		w.line(append(w.buf, '\n'))
		w.buf = nil
	}
}

// heldOutput keeps output until it is known whether to show it. Past maxHeld
// the oldest is dropped, because the end is where a failure says what it was.
type heldOutput struct {
	buf     []byte
	dropped int
}

const maxHeld = 1 << 20

func (h *heldOutput) add(s string) {
	h.buf = append(h.buf, s...)
	if len(h.buf) > 2*maxHeld {
		cut := len(h.buf) - maxHeld
		h.dropped += cut
		h.buf = append(h.buf[:0], h.buf[cut:]...)
	}
}

func (h *heldOutput) text() string {
	text := string(h.buf)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if h.dropped > 0 {
		text = fmt.Sprintf("dev: %d bytes of earlier output dropped\n", h.dropped) + text
	}
	return text
}
