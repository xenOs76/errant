// Package tui provides a Devenv-style Bubble Tea progress view with a pinned
// task checklist and a bounded rolling output viewport.
package tui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-isatty"
)

const (
	defaultViewportLines = 10
	expandedLines        = 20
	maxRingLines         = 2000
	defaultBoxWidth      = 88
	errorTailLines       = 40
)

// TaskState represents the execution state of a single task in the checklist.
type TaskState int

const (
	StatePending TaskState = iota
	StateRunning
	StateDone
	StateSkipped
	StateFailed
)

// Options configures Runner behavior.
type Options struct {
	Plain bool
	Out   io.Writer
	Err   io.Writer
}

type taskEntry struct {
	Name    string
	State   TaskState
	Started time.Time
	Elapsed time.Duration
}

type logLineMsg string

type taskUpdateMsg struct {
	Index int
	State TaskState
}

type tickMsg time.Time

type doneMsg struct {
	Err error
}

// Runner coordinates a pinned task list + rolling log viewport (or plain output in non-TTY/plain mode).
type Runner struct {
	title   string
	tasks   []taskEntry
	plain   bool
	out     io.Writer
	errOut  io.Writer
	program *tea.Program

	mu      sync.Mutex
	ring    []string
	closed  bool
	writers []*lineWriter
}

// IsInteractiveTTY reports whether w is an interactive terminal device.
func IsInteractiveTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}

	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

// NewRunner creates a Runner for the given title and ordered task names.
func NewRunner(title string, taskNames []string, opts Options) *Runner {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	errOut := opts.Err
	if errOut == nil {
		errOut = os.Stderr
	}

	plain := opts.Plain || !IsInteractiveTTY(out)

	tasks := make([]taskEntry, len(taskNames))
	for i, name := range taskNames {
		tasks[i] = taskEntry{Name: name, State: StatePending}
	}

	return &Runner{
		title:  title,
		tasks:  tasks,
		plain:  plain,
		out:    out,
		errOut: errOut,
	}
}

// IsPlain reports whether the runner is operating in sequential plain-text mode.
func (r *Runner) IsPlain() bool {
	return r.plain
}

// LogWriter returns an io.Writer that streams lines into the rolling viewport (or plain stdout).
func (r *Runner) LogWriter() io.Writer {
	if r.plain {
		return r.out
	}

	lw := &lineWriter{runner: r}

	r.mu.Lock()
	r.writers = append(r.writers, lw)
	r.mu.Unlock()

	return lw
}

func (r *Runner) flushLogWriters() {
	r.mu.Lock()
	writers := slices.Clone(r.writers)
	r.mu.Unlock()

	for _, lw := range writers {
		lw.Flush()
	}
}

// Printf writes a formatted log line to the runner's output.
func (r *Runner) Printf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}

	_, _ = io.WriteString(r.LogWriter(), line)
}

// StartTask marks task idx as running.
func (r *Runner) StartTask(idx int) {
	r.updateTask(idx, StateRunning)
}

// CompleteTask marks task idx as completed.
func (r *Runner) CompleteTask(idx int) {
	r.updateTask(idx, StateDone)
}

// SkipTask marks task idx as skipped.
func (r *Runner) SkipTask(idx int) {
	r.updateTask(idx, StateSkipped)
}

// FailTask marks task idx as failed.
func (r *Runner) FailTask(idx int) {
	r.updateTask(idx, StateFailed)
}

func (r *Runner) updateTask(idx int, state TaskState) {
	if idx < 0 || idx >= len(r.tasks) {
		return
	}

	if r.plain {
		if state == StateRunning {
			fmt.Fprintf(r.out, "==> [%s] %s\n", r.title, r.tasks[idx].Name)
		}

		return
	}

	r.mu.Lock()
	closed := r.closed
	p := r.program
	r.mu.Unlock()

	if !closed && p != nil {
		p.Send(taskUpdateMsg{Index: idx, State: state})
	}
}

func (r *Runner) appendLogLine(line string) {
	r.mu.Lock()

	r.ring = append(r.ring, line)
	if len(r.ring) > maxRingLines {
		r.ring = r.ring[len(r.ring)-maxRingLines:]
	}

	closed := r.closed
	p := r.program
	r.mu.Unlock()

	if !closed && p != nil {
		p.Send(logLineMsg(line))
	}
}

// Tail returns up to n most recent log lines captured by the runner.
func (r *Runner) Tail(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if n <= 0 || len(r.ring) <= n {
		cp := make([]string, len(r.ring))
		copy(cp, r.ring)

		return cp
	}

	cp := make([]string, n)
	copy(cp, r.ring[len(r.ring)-n:])

	return cp
}

// Run executes fn while rendering the live TUI (or plain sequential output).
func (r *Runner) Run(ctx context.Context, fn func(r *Runner) error) error {
	if r.plain {
		return fn(r)
	}

	m := newModel(r.title, r.tasks)
	p := tea.NewProgram(m, tea.WithOutput(r.out), tea.WithContext(ctx))

	r.mu.Lock()
	r.program = p
	r.mu.Unlock()

	var workErr error

	workDone := make(chan struct{})

	go func() {
		defer close(workDone)

		workErr = fn(r)

		r.flushLogWriters()
		p.Send(doneMsg{Err: workErr})
	}()

	_, runErr := p.Run()

	<-workDone
	r.markClosed()

	if runErr != nil {
		return fmt.Errorf("running TUI: %w", runErr)
	}

	if workErr != nil {
		if tail := r.Tail(errorTailLines); len(tail) > 0 {
			fmt.Fprintln(r.errOut, "\n--- Recent output ---")

			for _, line := range tail {
				fmt.Fprintln(r.errOut, line)
			}
		}

		return workErr
	}

	return nil
}

func (r *Runner) markClosed() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

type lineWriter struct {
	runner *Runner
	mu     sync.Mutex
	buf    bytes.Buffer
}

// Write buffers bytes and forwards complete non-empty lines to the runner's log ring.
func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n, _ := w.buf.Write(p)

	for {
		data := w.buf.Bytes()

		idx := bytes.IndexAny(data, "\n\r")
		if idx < 0 {
			break
		}

		line := strings.TrimRight(string(data[:idx]), "\r\n")
		w.buf.Next(idx + 1)

		if line != "" {
			w.runner.appendLogLine(line)
		}
	}

	return n, nil
}

// Flush forwards any remaining buffered bytes as a final log line.
func (w *lineWriter) Flush() {
	w.mu.Lock()
	rem := strings.TrimRight(w.buf.String(), "\r\n")
	w.buf.Reset()
	w.mu.Unlock()

	if rem != "" {
		w.runner.appendLogLine(rem)
	}
}

type model struct {
	title     string
	tasks     []taskEntry
	logs      []string
	maxLines  int
	expanded  bool
	scrollOff int
	autoTail  bool
	width     int
	spinner   spinner.Model
	done      bool
	err       error
}

func newModel(title string, tasks []taskEntry) model {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))

	cp := make([]taskEntry, len(tasks))
	copy(cp, tasks)

	return model{
		title:    title,
		tasks:    cp,
		maxLines: defaultViewportLines,
		autoTail: true,
		width:    defaultBoxWidth,
		spinner:  sp,
	}
}

// Init starts the Bubble Tea spinner and periodic elapsed-time tick commands.
func (m model) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(250*time.Millisecond, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// Update handles Bubble Tea window, key, timer, task, and log messages.
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 20 {
			m.width = msg.Width - 4
		}

		return m, nil
	case tea.KeyMsg:
		return m.handleKey(msg)
	case spinner.TickMsg:
		var cmd tea.Cmd

		m.spinner, cmd = m.spinner.Update(msg)

		return m, cmd
	case tickMsg:
		if m.done {
			return m, nil
		}

		now := time.Now()

		for i := range m.tasks {
			if m.tasks[i].State == StateRunning && !m.tasks[i].Started.IsZero() {
				m.tasks[i].Elapsed = now.Sub(m.tasks[i].Started)
			}
		}

		return m, tickCmd()
	case taskUpdateMsg:
		m.applyTaskUpdate(msg)

		return m, nil
	case logLineMsg:
		m.logs = append(m.logs, string(msg))
		if len(m.logs) > maxRingLines {
			m.logs = m.logs[len(m.logs)-maxRingLines:]
		}

		if m.autoTail {
			m.scrollOff = max(0, len(m.logs)-m.maxLines)
		}

		return m, nil
	case doneMsg:
		m.done = true
		m.err = msg.Err

		return m, tea.Quit
	}

	return m, nil
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "v":
		m.expanded = !m.expanded
		if m.expanded {
			m.maxLines = expandedLines
		} else {
			m.maxLines = defaultViewportLines
		}

		if m.autoTail {
			m.scrollOff = max(0, len(m.logs)-m.maxLines)
		}
	case "up", "k":
		m.autoTail = false
		if m.scrollOff > 0 {
			m.scrollOff--
		}
	case "down", "j":
		maxOff := max(0, len(m.logs)-m.maxLines)
		if m.scrollOff < maxOff {
			m.scrollOff++
		}

		if m.scrollOff >= maxOff {
			m.autoTail = true
		}
	default:
	}

	return m, nil
}

func (m *model) applyTaskUpdate(msg taskUpdateMsg) {
	if msg.Index < 0 || msg.Index >= len(m.tasks) {
		return
	}

	now := time.Now()
	t := &m.tasks[msg.Index]
	t.State = msg.State

	if msg.State == StateRunning {
		t.Started = now
		t.Elapsed = 0
	} else if !t.Started.IsZero() {
		t.Elapsed = now.Sub(t.Started)
	}
}

// View renders the task checklist and rolling log viewport box.
func (m model) View() string {
	var sb strings.Builder

	header := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")).Render(m.title)
	sb.WriteString(header + "\n\n")

	doneStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	skipStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	failStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	pendStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("241"))

	for _, t := range m.tasks {
		switch t.State {
		case StateDone:
			fmt.Fprintf(&sb, "  %s %s (%s)\n", doneStyle.Render("✓"), t.Name, t.Elapsed.Round(100*time.Millisecond))
		case StateRunning:
			fmt.Fprintf(&sb, "  %s %s (%s)\n", m.spinner.View(), t.Name, t.Elapsed.Round(100*time.Millisecond))
		case StateSkipped:
			fmt.Fprintf(&sb, "  %s %s\n", skipStyle.Render("–"), skipStyle.Render(t.Name))
		case StateFailed:
			fmt.Fprintf(&sb, "  %s %s (%s)\n", failStyle.Render("✗"), t.Name, t.Elapsed.Round(100*time.Millisecond))
		case StatePending:
			fmt.Fprintf(&sb, "  %s %s\n", pendStyle.Render("○"), pendStyle.Render(t.Name))
		default:
		}
	}

	visible := m.visibleLogLines()
	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("240")).
		Padding(0, 1).
		Width(m.width).
		Render(strings.Join(visible, "\n"))

	sb.WriteString("\n" + box + "\n")
	sb.WriteString(pendStyle.Render("  [v] toggle height  •  [↑/↓] scroll  •  [q] detach") + "\n")

	return sb.String()
}

func (m model) visibleLogLines() []string {
	end := min(len(m.logs), m.scrollOff+m.maxLines)
	start := min(m.scrollOff, end)

	visible := make([]string, 0, m.maxLines)
	for _, line := range m.logs[start:end] {
		if m.width > 6 {
			line = ansi.Truncate(line, m.width-4, "...")
		}

		visible = append(visible, line)
	}

	for len(visible) < m.maxLines {
		visible = append(visible, "")
	}

	return visible
}
