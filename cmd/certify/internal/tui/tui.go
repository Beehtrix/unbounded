// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

// Package tui renders both an interactive ANSI terminal dashboard (using
// golang.org/x/term) and clean non-TTY console output / scorecards for certify.
package tui

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
	"golang.org/x/term"

	"github.com/Azure/unbounded/cmd/certify/internal/host"
	"github.com/Azure/unbounded/cmd/certify/internal/runner"
	"github.com/Azure/unbounded/cmd/certify/internal/suite"
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// SuiteChoice describes an embedded suite in the interactive launcher.
type SuiteChoice struct {
	Name        string
	DisplayName string
	Stages      []string
	Description string
}

// IsTTY reports whether f is connected to an interactive terminal.
func IsTTY(f *os.File) bool {
	if f == nil {
		return false
	}

	return term.IsTerminal(int(f.Fd()))
}

func writeOut(w io.Writer, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		return
	}
}

// SelectSuite opens a full-screen two-pane keyboard picker on stdin/stdout to
// choose a certification suite when `certify` is launched interactively.
func SelectSuite(choices []SuiteChoice, inv *host.Inventory, engineName, gpuDevices string) (string, error) {
	if len(choices) == 0 {
		return "", fmt.Errorf("no embedded suites available")
	}

	inFD := int(os.Stdin.Fd())

	oldState, err := term.MakeRaw(inFD)
	if err != nil {
		return "", fmt.Errorf("enable raw terminal: %w", err)
	}

	defer func() {
		_ = term.Restore(inFD, oldState) //nolint:errcheck // best-effort terminal restore

		writeOut(os.Stdout, "\x1b[?25h\x1b[?1049l")
	}()

	writeOut(os.Stdout, "\x1b[?1049h\x1b[?25l")

	selected := 0

	render := func() {
		w, h, szErr := term.GetSize(int(os.Stdout.Fd()))
		if szErr != nil || w < 50 || h < 14 {
			w, h = 100, 28
		}

		cBorder := color.New(color.FgHiBlack)
		cTitle := color.New(color.Bold, color.FgHiCyan)
		cBold := color.New(color.Bold, color.FgHiWhite)
		cDim := color.New(color.FgHiBlack)

		var b strings.Builder

		b.WriteString("\x1b[H")

		// Header box
		topLine := fmt.Sprintf(" %s  %s │ %s │ %s",
			cTitle.Sprint("UNBOUNDED CERTIFY"),
			cBold.Sprint(hostSummary(inv)),
			gpuSummary(inv, gpuDevices),
			cDim.Sprint("engine: "+engineName),
		)
		writeBoxLine(&b, cBorder.Sprint("╭"+strings.Repeat("─", max(2, w-2))+"╮"))
		writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(topLine, w-2), w-2)+cBorder.Sprint("│"))
		writeBoxLine(&b, cBorder.Sprint("╰"+strings.Repeat("─", max(2, w-2))+"╯"))

		bodyH := max(6, h-5)
		leftW := min(36, max(24, w*38/100))
		rightW := max(20, w-leftW-3)

		var leftRows []string

		leftRows = append(leftRows, cBold.Sprint(" SUITES"))
		leftRows = append(leftRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

		for i, c := range choices {
			prefix := "   "
			nameStyle := color.New(color.FgWhite)

			if i == selected {
				prefix = color.New(color.Bold, color.FgHiCyan).Sprint(" ▸ ")
				nameStyle = color.New(color.Bold, color.FgHiCyan)
			}

			countTag := cDim.Sprintf("%2d", len(c.Stages))
			nameW := max(10, leftW-8)
			leftRows = append(leftRows, fmt.Sprintf("%s%s %s", prefix, padRightANSI(nameStyle.Sprint(truncate(c.Name, nameW)), nameW), countTag))
		}

		if inv != nil && len(inv.GPUs) > 0 {
			leftRows = append(leftRows, "")
			leftRows = append(leftRows, cBold.Sprint(" HOST GPUS"))
			leftRows = append(leftRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

			busyByUUID := make(map[string]host.ComputeApp, len(inv.Apps))
			for _, a := range inv.Apps {
				busyByUUID[a.GPUUUID] = a
			}

			for _, g := range inv.GPUs {
				tag := color.New(color.FgGreen).Sprint("idle")
				if app, busy := busyByUUID[g.UUID]; busy {
					tag = color.New(color.FgYellow).Sprintf("busy(%s)", truncate(shortProc(app.ProcessName), 10))
				}

				leftRows = append(leftRows, fmt.Sprintf("  GPU %d %s %s", g.Index, cDim.Sprint(shortGPUName(g.Name)), tag))
			}
		}

		cur := choices[selected]

		var rightRows []string

		rightRows = append(rightRows, cTitle.Sprint(" "+truncate(cur.Name, rightW-1)))
		rightRows = append(rightRows, " "+truncate(cur.DisplayName, rightW-1))
		rightRows = append(rightRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, rightW-2))))
		rightRows = append(rightRows, cBold.Sprintf(" Stages (%d):", len(cur.Stages)))

		for i, st := range cur.Stages {
			if len(rightRows) >= bodyH-1 {
				rightRows = append(rightRows, cDim.Sprintf("   … +%d more stages", len(cur.Stages)-i))

				break
			}

			rightRows = append(rightRows, fmt.Sprintf("   %2d. %s", i+1, truncate(st, max(8, rightW-8))))
		}

		for row := range bodyH {
			lt := ""
			if row < len(leftRows) {
				lt = leftRows[row]
			}

			rt := ""
			if row < len(rightRows) {
				rt = rightRows[row]
			}

			writeBoxLine(&b, padRightANSI(truncateANSI(lt, leftW), leftW)+cBorder.Sprint(" │ ")+truncateANSI(rt, rightW))
		}

		writeBoxLine(&b, cBorder.Sprint(strings.Repeat("─", w)))
		writeLastLine(&b, cDim.Sprint(truncate(" ↑/↓ or j/k select suite  ·  Enter launch  ·  q quit", w)))
		writeOut(os.Stdout, b.String())
	}

	render()

	buf := make([]byte, 3)

	for {
		n, rErr := os.Stdin.Read(buf)
		if rErr != nil || n == 0 {
			return "", fmt.Errorf("canceled")
		}

		switch {
		case buf[0] == 'q' || buf[0] == 3 || (buf[0] == 27 && n == 1):
			return "", fmt.Errorf("canceled")
		case buf[0] == '\r' || buf[0] == '\n':
			return choices[selected].Name, nil
		case buf[0] == 'j' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'B'):
			selected = (selected + 1) % len(choices)
		case buf[0] == 'k' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'A'):
			selected = (selected - 1 + len(choices)) % len(choices)
		}

		render()
	}
}

// Dashboard manages live interactive TUI rendering during runner.Run.
type Dashboard struct {
	mu           sync.Mutex
	suite        *suite.CompiledSuite
	inv          *host.Inventory
	engineName   string
	gpuDevices   string
	startedAt    time.Time
	finishedAt   *time.Time
	runStatus    string
	stages       []runner.StageResult
	logs         [][]string
	selected     int
	active       int
	scrollOffset int
	followActive bool
	spinIdx      int
	runDone      bool
	closed       bool
	cancelRun    context.CancelFunc
	stopCh       chan struct{}
	exitCh       chan struct{}
	oldState     *term.State
	inFD         int
	out          io.Writer
}

// NewDashboard creates a TUI dashboard bound to a compiled suite.
func NewDashboard(
	s *suite.CompiledSuite,
	inv *host.Inventory,
	engineName, gpuDevices string,
	cancel context.CancelFunc,
) *Dashboard {
	stages := make([]runner.StageResult, len(s.Stages))
	logs := make([][]string, len(s.Stages))

	for i, st := range s.Stages {
		stages[i] = runner.StageResult{
			Name:        st.Name,
			Phase:       st.Phase,
			DisplayName: st.DisplayName,
			Image:       st.Image,
			State:       runner.StatePending,
			Optional:    st.Optional,
		}
	}

	return &Dashboard{
		suite:        s,
		inv:          inv,
		engineName:   engineName,
		gpuDevices:   cmp.Or(gpuDevices, "all"),
		startedAt:    time.Now(),
		runStatus:    "Running",
		stages:       stages,
		logs:         logs,
		followActive: true,
		cancelRun:    cancel,
		stopCh:       make(chan struct{}),
		exitCh:       make(chan struct{}),
		inFD:         int(os.Stdin.Fd()),
		out:          os.Stdout,
	}
}

// Start switches to the alternate screen and starts keyboard + refresh loops.
func (d *Dashboard) Start() error {
	oldState, err := term.MakeRaw(d.inFD)
	if err != nil {
		return err
	}

	d.oldState = oldState
	writeOut(d.out, "\x1b[?1049h\x1b[?25l")

	d.render()

	go d.refreshLoop()
	go d.inputLoop()

	return nil
}

// MarkFinished updates the header with the final suite status so the user can
// browse completed stage logs and metrics before pressing Enter or q.
func (d *Dashboard) MarkFinished(status string) {
	d.mu.Lock()
	now := time.Now()
	d.finishedAt = &now
	d.runStatus = status
	d.runDone = true
	d.mu.Unlock()

	d.render()
}

// WaitUntilExit blocks until the user dismisses the finished TUI (Enter/q) or
// ctx is canceled.
func (d *Dashboard) WaitUntilExit(ctx context.Context) {
	select {
	case <-d.exitCh:
	case <-ctx.Done():
	}
}

// Stop restores the terminal to its original state.
func (d *Dashboard) Stop() {
	d.mu.Lock()
	alreadyClosed := d.closed
	d.closed = true
	d.mu.Unlock()

	if !alreadyClosed {
		close(d.stopCh)
	}

	if d.oldState != nil {
		_ = term.Restore(d.inFD, d.oldState) //nolint:errcheck // best-effort terminal restore
		d.oldState = nil
	}

	writeOut(d.out, "\x1b[?25h\x1b[?1049l")
}

// HandleEvent processes live callbacks from runner.Run.
func (d *Dashboard) HandleEvent(ev runner.Event) {
	d.mu.Lock()

	switch ev.Kind {
	case runner.EventStageState:
		if ev.StageIndex >= 0 && ev.StageIndex < len(d.stages) {
			d.stages[ev.StageIndex].State = ev.State
			if d.stages[ev.StageIndex].StartedAt == nil {
				now := time.Now().UTC()
				d.stages[ev.StageIndex].StartedAt = &now
			}

			d.active = ev.StageIndex
			if d.followActive {
				d.selected = ev.StageIndex
				d.scrollOffset = 0
			}
		}

	case runner.EventLogLine:
		if ev.StageIndex >= 0 && ev.StageIndex < len(d.logs) {
			lines := append(d.logs[ev.StageIndex], ev.Line)
			if len(lines) > 500 {
				lines = lines[len(lines)-500:]
			}

			d.logs[ev.StageIndex] = lines
		}

	case runner.EventStageDone:
		if ev.StageIndex >= 0 && ev.StageIndex < len(d.stages) && ev.Result != nil {
			d.stages[ev.StageIndex] = *ev.Result
		}
	}

	d.mu.Unlock()
}

func (d *Dashboard) refreshLoop() {
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.mu.Lock()
			d.spinIdx = (d.spinIdx + 1) % len(spinnerFrames)
			d.mu.Unlock()
			d.render()
		}
	}
}

func (d *Dashboard) inputLoop() {
	buf := make([]byte, 3)

	signalExit := func() {
		select {
		case <-d.exitCh:
		default:
			close(d.exitCh)
		}
	}

	for {
		select {
		case <-d.stopCh:
			return
		default:
		}

		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			signalExit()

			return
		}

		d.mu.Lock()

		switch {
		case buf[0] == 'q' || buf[0] == 3:
			if d.runDone {
				d.mu.Unlock()
				signalExit()

				return
			}

			if d.cancelRun != nil {
				d.cancelRun()
			}
		case (buf[0] == '\r' || buf[0] == '\n') && d.runDone:
			d.mu.Unlock()
			signalExit()

			return
		case buf[0] == 'f':
			d.followActive = !d.followActive
			if d.followActive {
				d.selected = d.active
				d.scrollOffset = 0
			}
		case buf[0] == 'j' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'B'):
			d.followActive = false
			if d.selected < len(d.stages)-1 {
				d.selected++
				d.scrollOffset = 0
			}
		case buf[0] == 'k' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'A'):
			d.followActive = false
			if d.selected > 0 {
				d.selected--
				d.scrollOffset = 0
			}
		}

		d.mu.Unlock()
		d.render()
	}
}

func (d *Dashboard) render() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return
	}

	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || w < 50 || h < 14 {
		w, h = 110, 30
	}

	completed, passed, failed := 0, 0, 0

	for _, st := range d.stages {
		if isTerminalState(st.State) {
			completed++
		}

		switch st.State {
		case runner.StatePassed:
			passed++
		case runner.StateFailed, runner.StateError:
			failed++
		}
	}

	elapsed := time.Since(d.startedAt).Round(time.Second)
	if d.finishedAt != nil {
		elapsed = d.finishedAt.Sub(d.startedAt).Round(100 * time.Millisecond)
	}

	cBorder := color.New(color.FgHiBlack)
	cTitle := color.New(color.Bold, color.FgHiCyan)
	cBold := color.New(color.Bold, color.FgHiWhite)
	cDim := color.New(color.FgHiBlack)

	var b strings.Builder

	b.WriteString("\x1b[H")

	// Top rounded header box (4 lines) + bodyH + footer (2 lines) == exact h lines (no scroll!).
	header1 := fmt.Sprintf(" %s %s │ %s │ %s │ %s",
		cTitle.Sprint("CERTIFY"),
		cBold.Sprint(d.suite.Name),
		hostSummary(d.inv),
		gpuSummary(d.inv, d.gpuDevices),
		d.engineName,
	)

	barWidth := min(22, max(10, w/5))
	filled := 0

	if len(d.stages) > 0 {
		filled = (completed * barWidth) / len(d.stages)
	}

	barColor := color.New(color.FgCyan)
	if d.runStatus == "Passed" {
		barColor = color.New(color.FgGreen)
	} else if d.runStatus == "Failed" || failed > 0 {
		barColor = color.New(color.FgRed)
	}

	bar := barColor.Sprint(strings.Repeat("█", filled)) + cDim.Sprint(strings.Repeat("░", barWidth-filled))
	header2 := fmt.Sprintf(" [%s] %d/%d  %s %s │ %s │ %s",
		bar, completed, len(d.stages),
		color.New(color.FgGreen).Sprintf("%d✓", passed),
		color.New(color.FgRed).Sprintf("%d✗", failed),
		colorStatus(d.runStatus),
		elapsed,
	)

	writeBoxLine(&b, cBorder.Sprint("╭"+strings.Repeat("─", max(2, w-2))+"╮"))
	writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(header1, w-2), w-2)+cBorder.Sprint("│"))
	writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(header2, w-2), w-2)+cBorder.Sprint("│"))
	writeBoxLine(&b, cBorder.Sprint("╰"+strings.Repeat("─", max(2, w-2))+"╯"))

	leftW := min(40, max(26, w*38/100))
	rightW := max(20, w-leftW-3)
	bodyH := max(6, h-6)

	// Scroll window for left stage list when suite has many stages (e.g. gpu-extended 20 stages)
	listStart := 0
	visibleStageSlots := max(1, bodyH-2)

	if d.selected >= visibleStageSlots {
		listStart = d.selected - visibleStageSlots + 1
	}

	var leftLines []string

	leftLines = append(leftLines, cBold.Sprintf(" STAGES (%d/%d)", completed, len(d.stages)))
	leftLines = append(leftLines, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

	for i := listStart; i < len(d.stages) && len(leftLines) < bodyH; i++ {
		leftLines = append(leftLines, d.formatStageRow(i, d.stages[i], leftW))
	}

	sel := d.stages[d.selected]
	rightLines := d.buildRightPane(sel, d.logs[d.selected], rightW, bodyH)

	for row := range bodyH {
		leftText := ""
		if row < len(leftLines) {
			leftText = leftLines[row]
		}

		rightText := ""
		if row < len(rightLines) {
			rightText = rightLines[row]
		}

		writeBoxLine(&b, padRightANSI(truncateANSI(leftText, leftW), leftW)+cBorder.Sprint(" │ ")+truncateANSI(rightText, rightW))
	}

	// Footer (no trailing newline on last row so row 1 never scrolls off!)
	followTag := "off"
	if d.followActive {
		followTag = "on"
	}

	footer := fmt.Sprintf(" ↑/↓ or j/k inspect stage  ·  f follow active (%s)  ·  q / Ctrl+C cancel", followTag)
	if d.runDone {
		footer = fmt.Sprintf(" Run %s  ·  ↑/↓ or j/k inspect stages  ·  Enter or q exit to summary", d.runStatus)
	}

	writeBoxLine(&b, cBorder.Sprint(strings.Repeat("─", w)))
	writeLastLine(&b, cDim.Sprint(truncate(footer, w)))

	writeOut(d.out, b.String())
}

func (d *Dashboard) formatStageRow(idx int, st runner.StageResult, maxW int) string {
	cursor := "  "
	nameStyle := color.New(color.FgWhite)

	if idx == d.selected {
		cursor = color.New(color.Bold, color.FgHiCyan).Sprint("▸ ")
		nameStyle = color.New(color.Bold, color.FgHiCyan)
	}

	badge := stateBadge(st.State, spinnerFrames[d.spinIdx])
	dur := stageDuration(st)
	nameMax := max(8, maxW-17)
	name := truncate(st.Name, nameMax)

	return fmt.Sprintf("%s%s %s %6s", cursor, badge, padRightANSI(nameStyle.Sprint(name), nameMax), dur)
}

func (d *Dashboard) buildRightPane(st runner.StageResult, logs []string, maxW, maxH int) []string {
	cBold := color.New(color.Bold, color.FgHiWhite)
	cCyan := color.New(color.FgCyan)
	cDim := color.New(color.FgHiBlack)

	var lines []string

	lines = append(lines, cBold.Sprint(truncate(st.DisplayName, maxW)))
	lines = append(lines, cDim.Sprint("image: "+truncate(shortImage(st.Image), max(8, maxW-7))))

	statusLine := fmt.Sprintf("state: %s", stateText(st.State))
	if st.Reason != "" {
		statusLine += cDim.Sprint(" (" + st.Reason + ")")
	}

	lines = append(lines, statusLine)

	if len(st.Measurements) > 0 {
		lines = append(lines, cCyan.Sprint("measurements:"))

		for _, k := range slices.Sorted(maps.Keys(st.Measurements)) {
			if k == "visibleDevices" || k == "coveredDevices" || k == "scriptResult" {
				continue
			}

			lines = append(lines, fmt.Sprintf("  %-26s %v", truncate(k, 26), st.Measurements[k]))
		}
	}

	if len(st.Assertions) > 0 {
		lines = append(lines, cCyan.Sprint("assertions:"))

		for _, a := range st.Assertions {
			mark := color.New(color.FgGreen).Sprint("✓")
			if !a.Passed {
				mark = color.New(color.FgRed).Sprint("✗")
			}

			msg := a.Name
			if !a.Passed && a.Message != "" {
				msg += ": " + a.Message
			}

			lines = append(lines, mark+" "+truncate(msg, max(8, maxW-2)))
		}
	}

	lines = append(lines, cDim.Sprint(strings.Repeat("┄", min(maxW, 64))))
	lines = append(lines, cCyan.Sprint("logs:"))

	logSlots := max(1, maxH-len(lines))
	start := max(0, len(logs)-logSlots)

	for _, l := range logs[start:] {
		lines = append(lines, truncate(sanitizeLine(l), maxW))
	}

	if len(lines) > maxH {
		lines = lines[:maxH]
	}

	return lines
}

// PlainReporter prints clean structured progress lines for --no-tui / non-TTY runs.
type PlainReporter struct {
	out     io.Writer
	verbose bool
}

// NewPlainReporter creates a non-interactive line reporter.
func NewPlainReporter(out io.Writer, verbose bool) *PlainReporter {
	return &PlainReporter{out: out, verbose: verbose}
}

// HandleEvent formats runner events for standard output.
func (p *PlainReporter) HandleEvent(ev runner.Event) {
	ts := time.Now().Format("15:04:05")

	switch ev.Kind {
	case runner.EventStageState:
		writeOut(p.out, fmt.Sprintf("[%s] %-24s %s\n", ts, ev.StageName, ev.State))
	case runner.EventLogLine:
		if p.verbose || strings.HasPrefix(ev.Line, "[certify]") {
			writeOut(p.out, fmt.Sprintf("[%s] %-24s %s\n", ts, ev.StageName, ev.Line))
		}
	case runner.EventStageDone:
		if ev.Result == nil {
			return
		}

		dur := fmt.Sprintf("%.1fs", ev.Result.DurationSecs)
		writeOut(p.out, fmt.Sprintf("[%s] %-24s %-7s (%s) %s\n",
			ts, ev.Result.Name, ev.Result.State, dur, ev.Result.Reason))
	}
}

// RenderSummary prints a concise final certification scorecard for both TUI
// post-run output and `certify status <output-dir>`.
func RenderSummary(out io.Writer, s *runner.Summary) {
	var b strings.Builder

	b.WriteString("\n")
	fmt.Fprintf(&b, "=== Certification Summary: %s ===\n", s.SuiteName)
	fmt.Fprintf(&b, "Run ID:     %s\n", s.RunID)
	fmt.Fprintf(&b, "Host:       %s\n", s.Hostname)
	fmt.Fprintf(&b, "Engine:     %s\n", s.Engine)
	fmt.Fprintf(&b, "GPUs:       %s (%d selected)\n", s.GPUDevices, len(s.GPUs))
	fmt.Fprintf(&b, "Status:     %s\n", colorStatus(s.Status))
	fmt.Fprintf(&b, "Artifacts:  %s\n\n", s.OutputDir)
	fmt.Fprintf(&b, "%-26s %-8s %-8s %-26s %s\n", "STAGE", "STATE", "TIME", "REASON", "KEY METRICS")
	b.WriteString(strings.Repeat("-", 96) + "\n")

	for _, st := range s.Stages {
		dur := fmt.Sprintf("%.1fs", st.DurationSecs)
		metrics := compactMetrics(st.Measurements)
		fmt.Fprintf(&b, "%-26s %-8s %-8s %-26s %s\n",
			truncate(st.Name, 26),
			st.State,
			dur,
			truncate(st.Reason, 26),
			metrics,
		)

		for _, a := range st.Assertions {
			if !a.Passed {
				fmt.Fprintf(&b, "   assertion failed: %s (%s): %s\n", a.Name, a.Metric, a.Message)
			}
		}
	}

	b.WriteString("\n")
	writeOut(out, b.String())
}

func writeBoxLine(b *strings.Builder, s string) {
	b.WriteString("\x1b[2K")
	b.WriteString(s)
	b.WriteString("\r\n")
}

func writeLastLine(b *strings.Builder, s string) {
	b.WriteString("\x1b[2K")
	b.WriteString(s)
}

func shortGPUName(name string) string {
	return strings.TrimSpace(strings.TrimPrefix(name, "NVIDIA "))
}

func shortProc(name string) string {
	if i := strings.Index(name, "::"); i > 0 {
		return name[:i]
	}

	return name
}

func compactMetrics(m map[string]any) string {
	if len(m) == 0 {
		return "-"
	}

	var parts []string

	for _, k := range slices.Sorted(maps.Keys(m)) {
		if k == "scriptResult" || k == "visibleDevices" || k == "coveredDevices" {
			continue
		}

		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}

	if len(parts) == 0 {
		return "-"
	}

	return strings.Join(parts, ", ")
}

func colorStatus(status string) string {
	switch status {
	case "Passed":
		return color.New(color.Bold, color.FgGreen).Sprint(status)
	case "Failed":
		return color.New(color.Bold, color.FgRed).Sprint(status)
	case "Running":
		return color.New(color.Bold, color.FgCyan).Sprint(status)
	default:
		return color.New(color.Bold, color.FgYellow).Sprint(status)
	}
}

func stateText(st runner.StageState) string {
	switch st {
	case runner.StatePassed:
		return color.New(color.Bold, color.FgGreen).Sprint(string(st))
	case runner.StateFailed:
		return color.New(color.Bold, color.FgRed).Sprint(string(st))
	case runner.StateError:
		return color.New(color.Bold, color.FgYellow).Sprint(string(st))
	case runner.StateRunning, runner.StatePulling:
		return color.New(color.Bold, color.FgCyan).Sprint(string(st))
	default:
		return color.New(color.FgHiBlack).Sprint(string(st))
	}
}

func stateBadge(st runner.StageState, spinner string) string {
	switch st {
	case runner.StatePassed:
		return color.New(color.Bold, color.FgGreen).Sprint("PASS")
	case runner.StateFailed:
		return color.New(color.Bold, color.FgRed).Sprint("FAIL")
	case runner.StateError:
		return color.New(color.Bold, color.FgYellow).Sprint("ERR ")
	case runner.StateSkipped:
		return color.New(color.FgHiBlack).Sprint("SKIP")
	case runner.StatePulling:
		return color.New(color.Bold, color.FgMagenta).Sprint(spinner + "PUL")
	case runner.StateRunning:
		return color.New(color.Bold, color.FgCyan).Sprint(spinner + "RUN")
	default:
		return color.New(color.FgHiBlack).Sprint("WAIT")
	}
}

func isTerminalState(st runner.StageState) bool {
	return st == runner.StatePassed || st == runner.StateFailed || st == runner.StateError || st == runner.StateSkipped
}

func stageDuration(st runner.StageResult) string {
	if st.DurationSecs > 0 {
		return fmt.Sprintf("%.1fs", st.DurationSecs)
	}

	if st.StartedAt != nil && !isTerminalState(st.State) {
		return fmt.Sprintf("%.0fs", time.Since(*st.StartedAt).Seconds())
	}

	return "-"
}

func hostSummary(inv *host.Inventory) string {
	if inv == nil || inv.Hostname == "" {
		return "localhost"
	}

	return inv.Hostname
}

func gpuSummary(inv *host.Inventory, devices string) string {
	if inv == nil || len(inv.GPUs) == 0 {
		return "0 GPUs"
	}

	sel, err := inv.SelectedGPUs(devices)
	if err != nil || len(sel) == 0 {
		return fmt.Sprintf("%dx %s", len(inv.GPUs), shortGPUName(inv.GPUs[0].Name))
	}

	if len(sel) == len(inv.GPUs) {
		return fmt.Sprintf("%dx %s", len(sel), shortGPUName(sel[0].Name))
	}

	return fmt.Sprintf("%d/%dx %s [%s]", len(sel), len(inv.GPUs), shortGPUName(sel[0].Name), devices)
}

func shortImage(img string) string {
	if repo, digest, ok := strings.Cut(img, "@sha256:"); ok && len(digest) > 12 {
		return repo + "@sha256:" + digest[:12] + "..."
	}

	return img
}

func truncate(s string, maxLen int) string {
	if maxLen <= 3 {
		return s
	}

	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}

	return string(r[:maxLen-1]) + "…"
}

func truncateANSI(s string, maxW int) string {
	if maxW <= 0 || visibleWidth(s) <= maxW {
		return s
	}

	var b strings.Builder

	vis := 0
	inEsc := false

	for _, r := range s {
		if inEsc {
			b.WriteRune(r)

			if r == 'm' {
				inEsc = false
			}

			continue
		}

		if r == '\x1b' {
			inEsc = true

			b.WriteRune(r)

			continue
		}

		if vis >= maxW-1 {
			b.WriteString("…\x1b[0m")

			break
		}

		b.WriteRune(r)

		vis++
	}

	return b.String()
}

func sanitizeLine(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\t", "  ")

	return s
}

func padRightANSI(s string, width int) string {
	visible := visibleWidth(s)
	if visible >= width {
		return s
	}

	return s + strings.Repeat(" ", width-visible)
}

func visibleWidth(s string) int {
	n := 0
	inEsc := false

	for _, r := range s {
		if inEsc {
			if r == 'm' {
				inEsc = false
			}

			continue
		}

		if r == '\x1b' {
			inEsc = true

			continue
		}

		n++
	}

	return n
}
