package tui

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/require"
)

func TestRunnerPlainModeAndTail(t *testing.T) {
	var out, errOut bytes.Buffer

	r := NewRunner("Test Up", []string{"Task 1", "Task 2"}, Options{
		Plain: true,
		Out:   &out,
		Err:   &errOut,
	})

	if !r.IsPlain() {
		t.Fatal("expected IsPlain() to be true")
	}

	err := r.Run(t.Context(), func(runner *Runner) error {
		runner.StartTask(0)
		runner.Printf("hello world")
		runner.CompleteTask(0)
		runner.SkipTask(1)

		return nil
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "==> [Test Up] Task 1") || !strings.Contains(got, "hello world") {
		t.Errorf("unexpected plain output: %q", got)
	}
}

func TestLineWriterAndModelView(t *testing.T) {
	r := NewRunner("Demo", []string{"Build", "Apply"}, Options{Plain: false})
	w := &lineWriter{runner: r}

	_, _ = w.Write([]byte("line one\nline two\rline three\n"))

	tail := r.Tail(2)
	if len(tail) != 2 || tail[0] != "line two" || tail[1] != "line three" {
		t.Fatalf("unexpected tail: %v", tail)
	}

	m := newModel("Demo", r.tasks)
	m.applyTaskUpdate(taskUpdateMsg{Index: 0, State: StateDone})
	m.applyTaskUpdate(taskUpdateMsg{Index: 1, State: StateRunning})

	next, _ := m.Update(logLineMsg("provisioning nginx..."))
	if updated, ok := next.(model); ok {
		m = updated
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	if updated, ok := next.(model); ok {
		m = updated
	}

	if !m.expanded || m.maxLines != expandedLines {
		t.Errorf("expected expanded viewport after 'v', got expanded=%v maxLines=%d", m.expanded, m.maxLines)
	}

	view := m.View()
	if !strings.Contains(view, "Build") || !strings.Contains(view, "provisioning nginx...") {
		t.Errorf("unexpected rendered view:\n%s", view)
	}
}

func TestRunnerPlainModeErrorPropagates(t *testing.T) {
	var out bytes.Buffer

	r := NewRunner("Fail", []string{"Step"}, Options{Plain: true, Out: &out})
	wantErr := errors.New("boom")

	err := r.Run(t.Context(), func(runner *Runner) error {
		runner.StartTask(0)
		runner.FailTask(0)

		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected boom error, got %v", err)
	}
}

func TestIsInteractiveTTYAndTailEdges(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.False(t, IsInteractiveTTY(&buf))

	f, err := os.Create(filepath.Join(t.TempDir(), "regular.txt"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	require.False(t, IsInteractiveTTY(f))

	r := NewRunner("Defaults", []string{"T1"}, Options{})
	for range maxRingLines + 5 {
		r.appendLogLine("entry")
	}

	require.Len(t, r.Tail(0), maxRingLines)
	require.Len(t, r.Tail(10), 10)
}

func TestModelUpdateKeysAndViewStates(t *testing.T) {
	t.Parallel()

	tasks := []taskEntry{
		{Name: "Pending", State: StatePending},
		{Name: "Running", State: StateRunning, Started: time.Now().Add(-time.Second)},
		{Name: "Done", State: StateDone, Elapsed: 2 * time.Second},
		{Name: "Skipped", State: StateSkipped},
		{Name: "Failed", State: StateFailed, Elapsed: time.Second},
	}

	m := newModel("All States", tasks)
	require.NotNil(t, m.Init())

	next, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 24})
	m, ok := next.(model)
	require.True(t, ok)
	require.Equal(t, 36, m.width)

	next, _ = m.Update(spinner.TickMsg{})
	m, ok = next.(model)
	require.True(t, ok)

	next, cmd := m.Update(tickMsg(time.Now()))
	m, ok = next.(model)
	require.True(t, ok)
	require.NotNil(t, cmd)

	// Add enough log lines to exercise scrolling & truncation.
	for i := range 25 {
		next, _ = m.Update(logLineMsg(strings.Repeat("x", 60) + string(rune('a'+i))))
		m, ok = next.(model)
		require.True(t, ok)
	}

	// Toggle expanded on & off.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	m, ok = next.(model)
	require.True(t, ok)
	require.True(t, m.expanded)

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	m, ok = next.(model)
	require.True(t, ok)
	require.False(t, m.expanded)

	// Scroll up then down to re-enable autoTail.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m, ok = next.(model)
	require.True(t, ok)
	require.False(t, m.autoTail)

	for range 2 {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
		m, ok = next.(model)
		require.True(t, ok)
	}

	require.True(t, m.autoTail)

	view := m.View()
	for _, want := range []string{"Pending", "Running", "Done", "Skipped", "Failed", "..."} {
		require.Contains(t, view, want)
	}

	// Done message stops tick loop.
	next, cmd = m.Update(doneMsg{})
	m, ok = next.(model)
	require.True(t, ok)
	require.True(t, m.done)
	require.NotNil(t, cmd)

	_, cmd = m.Update(tickMsg(time.Now()))
	require.Nil(t, cmd)
}

func TestModelQuitKey(t *testing.T) {
	t.Parallel()

	m := newModel("Quit", nil)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	require.NotNil(t, cmd)
}

func TestNonPlainRunnerStateUpdatesAndMarkClosed(t *testing.T) {
	t.Parallel()

	r := NewRunner("NonPlain", []string{"Step1"}, Options{Plain: false})
	r.StartTask(-1)
	r.StartTask(0)
	r.CompleteTask(0)
	r.SkipTask(0)
	r.FailTask(0)
	r.Printf("formatted %d", 1)
	r.markClosed()

	m := newModel("NonPlain", r.tasks)
	m.applyTaskUpdate(taskUpdateMsg{Index: -1, State: StateDone})

	next, _ := m.Update(taskUpdateMsg{Index: 0, State: StateRunning})
	m, ok := next.(model)
	require.True(t, ok)

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m, ok = next.(model)
	require.True(t, ok)

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m, ok = next.(model)
	require.True(t, ok)

	// Unhandled message type hits fallback return.
	_, cmd := m.Update(struct{}{})
	require.Nil(t, cmd)
}

func TestNonPlainLogWriterFlushAndDevNullTTY(t *testing.T) {
	t.Parallel()

	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = devNull.Close() })

	require.False(t, IsInteractiveTTY(devNull))

	r := &Runner{
		title:  "FlushTest",
		tasks:  []taskEntry{{Name: "Step1", State: StatePending}},
		out:    io.Discard,
		errOut: io.Discard,
	}

	w := r.LogWriter()
	_, err = io.WriteString(w, "line1\ntrailing-no-newline")
	require.NoError(t, err)

	r.flushLogWriters()

	tail := r.Tail(10)
	require.Equal(t, []string{"line1", "trailing-no-newline"}, tail)
}

func TestTickCmdAndPlainRunnerRun(t *testing.T) {
	t.Parallel()

	cmd := tickCmd()
	require.NotNil(t, cmd)

	var out bytes.Buffer

	r := NewRunner("PlainRun", []string{"One"}, Options{
		Plain: true,
		Out:   &out,
	})
	err := r.Run(t.Context(), func(runner *Runner) error {
		runner.StartTask(0)
		runner.CompleteTask(0)
		runner.appendLogLine("hello")

		return nil
	})
	require.NoError(t, err)
	require.Contains(t, out.String(), "PlainRun")
	require.Equal(t, []string{"hello"}, r.Tail(1))
}
