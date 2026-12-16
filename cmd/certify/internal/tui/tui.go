// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

// Package tui renders an interactive ANSI single-node GPU pre-certification TUI
// (using golang.org/x/term) as well as clean non-TTY console output and
// scorecards for certify.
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

// SuiteChoice describes an embedded single-node suite in the interactive launcher.
type SuiteChoice struct {
	Name        string
	DisplayName string
	Estimate    string
	Summary     string
	Stages      []string
}

// LaunchConfig captures the interactive TUI launcher selections.
type LaunchConfig struct {
	Suite      string
	GPUType    string
	GPUs       int
	GPUsSet    bool
	GPUDevices string
}

type viewMode int

const (
	viewDetail viewMode = iota
	viewSummary
	viewLogs
)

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

// ConfigureAndSelect opens a full-screen interactive launcher for single-node
// GPU pre-certification where the operator selects the suite, GPU type
// (e.g. gb200, b200, h100), GPU count (e.g. 4, 8), and target devices while
// previewing the exact equivalent CLI command.
func ConfigureAndSelect(
	choices []SuiteChoice,
	inv *host.Inventory,
	engineName string,
	initial LaunchConfig,
) (LaunchConfig, error) {
	if len(choices) == 0 {
		return LaunchConfig{}, fmt.Errorf("no embedded single-node suites available")
	}

	inFD := int(os.Stdin.Fd())

	oldState, err := term.MakeRaw(inFD)
	if err != nil {
		return LaunchConfig{}, fmt.Errorf("enable raw terminal: %w", err)
	}

	defer func() {
		_ = term.Restore(inFD, oldState) //nolint:errcheck // best-effort terminal restore

		writeOut(os.Stdout, "\x1b[?25h\x1b[?1049l")
	}()

	writeOut(os.Stdout, "\x1b[?1049h\x1b[?25l")

	// Build selectable GPU types: detected profile first (or auto), then all supported profiles.
	gpuTypes := append([]string{"auto"}, host.SupportedGPUTypes()...)

	typeIdx := 0

	if initial.GPUType != "" && !strings.EqualFold(initial.GPUType, "auto") {
		if idx := slices.Index(gpuTypes, strings.ToLower(initial.GPUType)); idx >= 0 {
			typeIdx = idx
		}
	} else if detected, ok := inv.DetectProfile(); ok {
		if idx := slices.Index(gpuTypes, detected.Type); idx >= 0 {
			typeIdx = idx
		}
	}

	// Build selectable GPU counts.
	gpuCounts := []int{4, 8, 2, 1}
	countIdx := 0

	desiredCount := initial.GPUs
	if desiredCount <= 0 {
		if gpuTypes[typeIdx] != "auto" {
			if p, pErr := host.LookupProfile(gpuTypes[typeIdx]); pErr == nil {
				desiredCount = p.DefaultGPUs
			}
		} else if inv != nil && len(inv.GPUs) > 0 {
			desiredCount = len(inv.GPUs)
		}
	}

	if desiredCount > 0 {
		if idx := slices.Index(gpuCounts, desiredCount); idx >= 0 {
			countIdx = idx
		} else {
			gpuCounts = append([]int{desiredCount}, gpuCounts...)
			countIdx = 0
		}
	}

	// Build selectable device modes ("all" + detected idle subset if some GPUs are busy).
	deviceModes := []string{"all"}

	if inv != nil {
		if idle := inv.IdleDeviceSpec(); idle != "" && len(inv.Apps) > 0 {
			deviceModes = append(deviceModes, idle)
		}
	}

	devIdx := 0

	if initial.GPUDevices != "" && !strings.EqualFold(initial.GPUDevices, "all") {
		if idx := slices.Index(deviceModes, initial.GPUDevices); idx >= 0 {
			devIdx = idx
		} else {
			deviceModes = append(deviceModes, initial.GPUDevices)
			devIdx = len(deviceModes) - 1
		}
	}

	selectedSuite := 0

	if initial.Suite != "" {
		for i, c := range choices {
			if c.Name == initial.Suite {
				selectedSuite = i

				break
			}
		}
	}

	buildCLICommand := func() string {
		parts := []string{"certify run", "--suite", choices[selectedSuite].Name}
		if gpuTypes[typeIdx] != "auto" {
			parts = append(parts, "--gpu-type", gpuTypes[typeIdx])
		}

		parts = append(parts, "--gpus", fmt.Sprintf("%d", gpuCounts[countIdx]))
		if deviceModes[devIdx] != "all" {
			parts = append(parts, "--gpu-devices", deviceModes[devIdx])
		}

		return strings.Join(parts, " ")
	}

	render := func() {
		w, h, szErr := term.GetSize(int(os.Stdout.Fd()))
		if szErr != nil || w < 60 || h < 16 {
			w, h = 104, 30
		}

		cBorder := color.New(color.FgHiBlack)
		cTitle := color.New(color.Bold, color.FgHiCyan)
		cBold := color.New(color.Bold, color.FgHiWhite)
		cDim := color.New(color.FgHiBlack)
		cAccent := color.New(color.Bold, color.FgHiYellow)

		var b strings.Builder

		b.WriteString("\x1b[H")

		// Header box explicitly establishing Single-Node GPU Pre-Certification.
		topLine := fmt.Sprintf(" %s  │  %s  │  %s",
			cTitle.Sprint("UNBOUNDED SINGLE-NODE GPU PRE-CERTIFICATION"),
			cBold.Sprint(hostSummary(inv)),
			cDim.Sprint(engineName),
		)
		writeBoxLine(&b, cBorder.Sprint("╭"+strings.Repeat("─", max(2, w-2))+"╮"))
		writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(topLine, w-2), w-2)+cBorder.Sprint("│"))
		writeBoxLine(&b, cBorder.Sprint("╰"+strings.Repeat("─", max(2, w-2))+"╯"))

		bodyH := max(8, h-6)
		leftW := min(38, max(28, w*40/100))
		rightW := max(20, w-leftW-3)

		var leftRows []string

		leftRows = append(leftRows, cBold.Sprint(" 1. SINGLE-NODE SUITE"))
		leftRows = append(leftRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

		for i, c := range choices {
			prefix := "   "
			nameStyle := color.New(color.FgWhite)

			if i == selectedSuite {
				prefix = color.New(color.Bold, color.FgHiCyan).Sprint(" ▸ ")
				nameStyle = color.New(color.Bold, color.FgHiCyan)
			}

			meta := cDim.Sprintf("%2d stg %5s", len(c.Stages), c.Estimate)
			nameW := max(10, leftW-16)
			leftRows = append(leftRows, fmt.Sprintf("%s%s %s", prefix, padRightANSI(nameStyle.Sprint(truncate(c.Name, nameW)), nameW), meta))
		}

		leftRows = append(leftRows, "")
		leftRows = append(leftRows, cBold.Sprint(" 2. HARDWARE CONFIG"))
		leftRows = append(leftRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

		typeLabel := gpuTypes[typeIdx]
		if p, pErr := host.LookupProfile(typeLabel); pErr == nil {
			typeLabel = fmt.Sprintf("%s (%s)", p.Type, p.HostArch)
		}

		leftRows = append(leftRows, fmt.Sprintf("  %s Type    : %s", cAccent.Sprint("[t]"), cBold.Sprint(typeLabel)))
		leftRows = append(leftRows, fmt.Sprintf("  %s GPUs    : %s", cAccent.Sprint("[g]"), cBold.Sprintf("%d", gpuCounts[countIdx])))
		leftRows = append(leftRows, fmt.Sprintf("  %s Devices : %s", cAccent.Sprint("[d]"), cBold.Sprint(deviceModes[devIdx])))

		if inv != nil && len(inv.GPUs) > 0 {
			leftRows = append(leftRows, "")
			leftRows = append(leftRows, cBold.Sprint(" DETECTED HOST GPUS"))
			leftRows = append(leftRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, leftW-2))))

			busyByUUID := make(map[string]host.ComputeApp, len(inv.Apps))
			for _, a := range inv.Apps {
				busyByUUID[a.GPUUUID] = a
			}

			for _, g := range inv.GPUs {
				tag := color.New(color.FgGreen).Sprint("idle")
				if app, busy := busyByUUID[g.UUID]; busy {
					tag = color.New(color.FgYellow).Sprintf("busy(%s)", truncate(shortProc(app.ProcessName), 9))
				}

				leftRows = append(leftRows, fmt.Sprintf("  GPU %d %-6s %s", g.Index, shortGPUName(g.Name), tag))
			}
		}

		cur := choices[selectedSuite]

		var rightRows []string

		rightRows = append(rightRows, cTitle.Sprint(" "+truncate(cur.Name, rightW-1)))
		if cur.Summary != "" {
			for _, line := range wrapText(cur.Summary, max(16, rightW-2)) {
				rightRows = append(rightRows, " "+line)
			}
		}

		rightRows = append(rightRows, cBorder.Sprint(" "+strings.Repeat("─", max(4, rightW-2))))
		rightRows = append(rightRows, cBold.Sprintf(" Stages (%d · est. %s):", len(cur.Stages), cur.Estimate))

		for i, st := range cur.Stages {
			if len(rightRows) >= bodyH-1 {
				rightRows = append(rightRows, cDim.Sprintf("   … +%d more stages", len(cur.Stages)-i))

				break
			}

			desc := stageDescription(st)
			line := fmt.Sprintf("   %2d. %s", i+1, st)

			if desc != "" && rightW > 46 {
				line = fmt.Sprintf("   %2d. %-20s %s", i+1, truncate(st, 20), cDim.Sprint(truncate(desc, max(8, rightW-29))))
			}

			rightRows = append(rightRows, line)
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

		// Live CLI command preview bar + keybar
		cmdLine := fmt.Sprintf(" %s %s", cDim.Sprint("CLI:"), color.New(color.FgGreen).Sprint(buildCLICommand()))
		writeBoxLine(&b, cBorder.Sprint(strings.Repeat("─", w)))
		writeBoxLine(&b, truncateANSI(cmdLine, w))
		writeLastLine(&b, cDim.Sprint(truncate(" ↑/↓ suite  ·  t GPU type  ·  g GPU count  ·  d devices  ·  Enter start  ·  q quit", w)))
		writeOut(os.Stdout, b.String())
	}

	render()

	buf := make([]byte, 3)

	for {
		n, rErr := os.Stdin.Read(buf)
		if rErr != nil || n == 0 {
			return LaunchConfig{}, fmt.Errorf("canceled")
		}

		switch {
		case buf[0] == 'q' || buf[0] == 3 || (buf[0] == 27 && n == 1):
			return LaunchConfig{}, fmt.Errorf("canceled")
		case buf[0] == '\r' || buf[0] == '\n':
			return LaunchConfig{
				Suite:      choices[selectedSuite].Name,
				GPUType:    gpuTypes[typeIdx],
				GPUs:       gpuCounts[countIdx],
				GPUsSet:    true,
				GPUDevices: deviceModes[devIdx],
			}, nil
		case buf[0] == 'j' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'B'):
			selectedSuite = (selectedSuite + 1) % len(choices)
		case buf[0] == 'k' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'A'):
			selectedSuite = (selectedSuite - 1 + len(choices)) % len(choices)
		case buf[0] == 't':
			typeIdx = (typeIdx + 1) % len(gpuTypes)
			// Auto-sync default GPU count for the newly picked GPU type (e.g. 4 for gb200, 8 for b200).
			if p, pErr := host.LookupProfile(gpuTypes[typeIdx]); pErr == nil {
				if idx := slices.Index(gpuCounts, p.DefaultGPUs); idx >= 0 {
					countIdx = idx
				}
			}
		case buf[0] == 'g':
			countIdx = (countIdx + 1) % len(gpuCounts)
		case buf[0] == 'd':
			devIdx = (devIdx + 1) % len(deviceModes)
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
	gpuType      string
	gpuDevices   string
	startedAt    time.Time
	finishedAt   *time.Time
	runStatus    string
	stages       []runner.StageResult
	logs         [][]string
	selected     int
	active       int
	mode         viewMode
	logScroll    int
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

// NewDashboard creates a TUI dashboard bound to a compiled single-node suite.
func NewDashboard(
	s *suite.CompiledSuite,
	inv *host.Inventory,
	engineName, gpuType, gpuDevices string,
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
		gpuType:      cmp.Or(gpuType, s.GPUType),
		gpuDevices:   cmp.Or(gpuDevices, "all"),
		startedAt:    time.Now(),
		runStatus:    "Running",
		stages:       stages,
		logs:         logs,
		mode:         viewDetail,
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

// MarkFinished updates the dashboard with the final suite verdict. If any stage
// failed, it automatically focuses the first failed stage so the operator sees
// the root failure immediately instead of a passing trailing stage.
func (d *Dashboard) MarkFinished(status string) {
	d.mu.Lock()
	now := time.Now()
	d.finishedAt = &now
	d.runStatus = status
	d.runDone = true
	d.followActive = false

	for i, st := range d.stages {
		if st.State == runner.StateFailed || st.State == runner.StateError {
			d.selected = i
			d.mode = viewDetail

			break
		}
	}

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
				d.logScroll = 0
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
		case buf[0] == 's' || buf[0] == '\t':
			if d.mode == viewSummary {
				d.mode = viewDetail
			} else {
				d.mode = viewSummary
			}
		case buf[0] == 'l':
			if d.mode == viewLogs {
				d.mode = viewDetail
			} else {
				d.mode = viewLogs
				d.logScroll = 0
			}
		case buf[0] == 'f':
			d.followActive = !d.followActive
			if d.followActive {
				d.selected = d.active
				d.logScroll = 0
			}
		case buf[0] == 'j' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'B'):
			if d.mode == viewLogs {
				if d.logScroll > 0 {
					d.logScroll--
				}
			} else {
				d.followActive = false
				if d.selected < len(d.stages)-1 {
					d.selected++
					d.logScroll = 0
				}
			}
		case buf[0] == 'k' || (n == 3 && buf[0] == 27 && buf[1] == '[' && buf[2] == 'A'):
			if d.mode == viewLogs {
				d.logScroll++
			} else {
				d.followActive = false
				if d.selected > 0 {
					d.selected--
					d.logScroll = 0
				}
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
	if err != nil || w < 56 || h < 14 {
		w, h = 104, 30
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

	elapsed := time.Since(d.startedAt)
	if d.finishedAt != nil {
		elapsed = d.finishedAt.Sub(d.startedAt)
	}

	cBorder := color.New(color.FgHiBlack)
	cTitle := color.New(color.Bold, color.FgHiCyan)
	cBold := color.New(color.Bold, color.FgHiWhite)
	cDim := color.New(color.FgHiBlack)

	var b strings.Builder

	b.WriteString("\x1b[H")

	hwTag := gpuSummary(d.inv, d.gpuType, d.gpuDevices)
	header1 := fmt.Sprintf(" %s │ %s │ %s │ %s",
		cTitle.Sprint("SINGLE-NODE PRE-CERT"),
		cBold.Sprint(d.suite.Name),
		hostSummary(d.inv),
		hwTag,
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
	header2 := fmt.Sprintf(" [%s] %d/%d  %s %s │ %s │ %s │ %s",
		bar, completed, len(d.stages),
		color.New(color.FgGreen).Sprintf("%d✓", passed),
		color.New(color.FgRed).Sprintf("%d✗", failed),
		colorStatus(d.runStatus),
		formatDuration(elapsed),
		cDim.Sprint(d.engineName),
	)

	writeBoxLine(&b, cBorder.Sprint("╭"+strings.Repeat("─", max(2, w-2))+"╮"))
	writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(header1, w-2), w-2)+cBorder.Sprint("│"))
	writeBoxLine(&b, cBorder.Sprint("│")+padRightANSI(truncateANSI(header2, w-2), w-2)+cBorder.Sprint("│"))
	writeBoxLine(&b, cBorder.Sprint("╰"+strings.Repeat("─", max(2, w-2))+"╯"))

	bodyH := max(6, h-6)

	switch d.mode {
	case viewSummary:
		rows := d.buildSummaryView(w, bodyH)
		for row := range bodyH {
			line := ""
			if row < len(rows) {
				line = rows[row]
			}

			writeBoxLine(&b, truncateANSI(line, w))
		}
	case viewLogs:
		rows := d.buildFullLogsView(d.stages[d.selected], d.logs[d.selected], w, bodyH)
		for row := range bodyH {
			line := ""
			if row < len(rows) {
				line = rows[row]
			}

			writeBoxLine(&b, truncateANSI(line, w))
		}
	default:
		leftW := min(38, max(26, w*38/100))
		rightW := max(20, w-leftW-3)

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
		rightLines := d.buildStageDetailPane(sel, d.logs[d.selected], rightW, bodyH)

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
	}

	followTag := "off"
	if d.followActive {
		followTag = "on"
	}

	var footer string

	switch {
	case d.mode == viewLogs:
		footer = fmt.Sprintf(" RAW LOGS: %s  ·  ↑/↓ scroll  ·  l back to detail  ·  s summary", d.stages[d.selected].Name)
	case d.mode == viewSummary:
		footer = " SCORECARD OVERVIEW  ·  s / Tab stage detail  ·  l raw logs  ·  Enter/q exit"
	case d.runDone:
		footer = fmt.Sprintf(" Run %s  ·  ↑/↓ stage  ·  s scorecard  ·  l raw logs  ·  Enter/q exit", d.runStatus)
	default:
		footer = fmt.Sprintf(" ↑/↓ stage  ·  s scorecard  ·  l logs  ·  f follow(%s)  ·  q cancel", followTag)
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

func (d *Dashboard) buildStageDetailPane(st runner.StageResult, logs []string, maxW, maxH int) []string {
	cBold := color.New(color.Bold, color.FgHiWhite)
	cCyan := color.New(color.FgCyan)
	cDim := color.New(color.FgHiBlack)

	var lines []string

	lines = append(lines, cBold.Sprint(truncate(st.DisplayName, maxW)))

	if desc := stageDescription(st.Name); desc != "" {
		for _, dl := range wrapText(desc, maxW) {
			lines = append(lines, cDim.Sprint(dl))
		}
	}

	lines = append(lines, cDim.Sprint(strings.Repeat("─", min(maxW, 64))))

	verdictLine := fmt.Sprintf("Status:   %s", stateText(st.State))
	if st.Reason != "" {
		verdictLine += "  " + cDim.Sprint("("+st.Reason+")")
	}

	lines = append(lines, verdictLine)
	lines = append(lines, fmt.Sprintf("Duration: %s   %s", stageDuration(st), cDim.Sprint(shortImage(st.Image))))

	if len(st.Measurements) > 0 {
		lines = append(lines, "")
		lines = append(lines, cCyan.Sprint("Results:"))

		for _, item := range formatMeasurements(st.Measurements) {
			lines = append(lines, fmt.Sprintf("  %-22s %s", item.label, cBold.Sprint(item.value)))
		}
	}

	if len(st.Assertions) > 0 {
		lines = append(lines, "")
		lines = append(lines, cCyan.Sprint("Checks:"))

		for _, a := range st.Assertions {
			mark := color.New(color.FgGreen).Sprint("✓")
			if !a.Passed {
				mark = color.New(color.FgRed).Sprint("✗")
			}

			msg := a.Name
			if !a.Passed && a.Message != "" {
				msg += ": " + a.Message
			}

			lines = append(lines, "  "+mark+" "+truncate(msg, max(8, maxW-4)))
		}
	}

	// Show only concise meaningful log lines (filter out wide nccl-tests numeric tables
	// and ctr layer progress trees; press 'l' for full raw logs).
	if remaining := maxH - len(lines) - 2; remaining >= 2 {
		filtered := meaningfulLogLines(logs)
		if len(filtered) > 0 {
			lines = append(lines, "")
			lines = append(lines, cCyan.Sprint("Recent Output:")+" "+cDim.Sprint("(press 'l' for full logs)"))

			start := max(0, len(filtered)-remaining)
			for _, fl := range filtered[start:] {
				lines = append(lines, "  "+truncate(fl, max(8, maxW-2)))
			}
		} else if len(logs) > 0 {
			lines = append(lines, "")
			lines = append(lines, cDim.Sprintf("(%d raw log lines captured - press 'l' to view)", len(logs)))
		}
	}

	if len(lines) > maxH {
		lines = lines[:maxH]
	}

	return lines
}

func (d *Dashboard) buildSummaryView(w, maxH int) []string {
	cBold := color.New(color.Bold, color.FgHiWhite)
	cDim := color.New(color.FgHiBlack)

	var lines []string

	lines = append(lines, cBold.Sprint(" SINGLE-NODE PRE-CERTIFICATION SCORECARD"))
	lines = append(lines, cDim.Sprint(" "+strings.Repeat("─", max(4, w-2))))
	lines = append(lines, fmt.Sprintf(" %-22s %-6s %-8s %s", "STAGE", "STATE", "TIME", "HEADLINE RESULT"))
	lines = append(lines, cDim.Sprint(" "+strings.Repeat("─", max(4, w-2))))

	for i, st := range d.stages {
		if len(lines) >= maxH {
			break
		}

		prefix := " "
		if i == d.selected {
			prefix = color.New(color.Bold, color.FgHiCyan).Sprint("▸")
		}

		badge := stateBadge(st.State, spinnerFrames[d.spinIdx])
		headline := stageHeadline(st)
		lines = append(lines, fmt.Sprintf("%s%-22s %s  %-7s %s",
			prefix, truncate(st.Name, 22), badge, stageDuration(st), truncate(headline, max(10, w-42))))
	}

	return lines
}

func (d *Dashboard) buildFullLogsView(st runner.StageResult, logs []string, w, maxH int) []string {
	cBold := color.New(color.Bold, color.FgHiWhite)
	cDim := color.New(color.FgHiBlack)

	var lines []string

	lines = append(lines, cBold.Sprintf(" LOGS: %s (%s) - %d lines", st.Name, st.State, len(logs)))
	lines = append(lines, cDim.Sprint(" "+strings.Repeat("─", max(4, w-2))))

	slots := max(1, maxH-2)
	end := max(0, len(logs)-d.logScroll)
	start := max(0, end-slots)

	for _, l := range logs[start:end] {
		lines = append(lines, " "+truncate(sanitizeLine(l), max(8, w-2)))
	}

	if len(logs) == 0 {
		lines = append(lines, cDim.Sprint(" (no logs captured yet)"))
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

		dur := formatDuration(time.Duration(ev.Result.DurationSecs * float64(time.Second)))
		writeOut(p.out, fmt.Sprintf("[%s] %-24s %-7s (%s) %s\n",
			ts, ev.Result.Name, ev.Result.State, dur, stageHeadline(*ev.Result)))
	}
}

// RenderSummary prints a concise final certification scorecard for both TUI
// post-run output and `certify status <output-dir>`.
func RenderSummary(out io.Writer, s *runner.Summary) {
	var b strings.Builder

	b.WriteString("\n")
	fmt.Fprintf(&b, "=== Single-Node GPU Pre-Certification Summary: %s ===\n", s.SuiteName)
	fmt.Fprintf(&b, "Run ID:     %s\n", s.RunID)
	fmt.Fprintf(&b, "Host:       %s\n", s.Hostname)
	fmt.Fprintf(&b, "Engine:     %s\n", s.Engine)

	gpuSpec := fmt.Sprintf("%s (%d selected)", s.GPUDevices, len(s.GPUs))
	if s.GPUType != "" {
		gpuSpec = fmt.Sprintf("%s, expected=%d, devices=%s (%d selected)", s.GPUType, s.ExpectedGPUs, s.GPUDevices, len(s.GPUs))
	}

	fmt.Fprintf(&b, "Hardware:   %s\n", gpuSpec)
	fmt.Fprintf(&b, "Status:     %s\n", colorStatus(s.Status))
	fmt.Fprintf(&b, "Artifacts:  %s\n\n", s.OutputDir)
	fmt.Fprintf(&b, "%-24s %-8s %-8s %s\n", "STAGE", "STATE", "TIME", "RESULT")
	b.WriteString(strings.Repeat("-", 92) + "\n")

	for _, st := range s.Stages {
		dur := stageDuration(st)
		fmt.Fprintf(&b, "%-24s %-8s %-8s %s\n",
			truncate(st.Name, 24),
			st.State,
			dur,
			stageHeadline(st),
		)

		for _, a := range st.Assertions {
			if !a.Passed {
				fmt.Fprintf(&b, "   check failed: %s (%s): %s\n", a.Name, a.Metric, a.Message)
			}
		}
	}

	b.WriteString("\n")
	writeOut(out, b.String())
}

type formattedMetric struct {
	label string
	value string
}

func formatMeasurements(m map[string]any) []formattedMetric {
	type spec struct {
		key   string
		label string
		unit  string
	}

	ordered := []spec{
		{"gpuArchitecture", "GPU Architecture", ""},
		{"observedGPUCount", "Observed GPUs", ""},
		{"coveredGPUCount", "Covered GPUs", ""},
		{"eccUncorrectableCount", "Uncorrectable ECC", ""},
		{"testCount", "DCGM Tests Run", ""},
		{"failedTestCount", "DCGM Failed Tests", ""},
		{"minAchievedTflops", "Min GEMM Throughput", " TFLOP/s"},
		{"maxAchievedTflops", "Max GEMM Throughput", " TFLOP/s"},
		{"failedGPUCount", "Failed GPUs", ""},
		{"collective", "Collective", ""},
		{"peakBusBandwidthGBps", "Peak Bus Bandwidth", " GB/s"},
		{"minimumBusBandwidthGBps", "Min Bus Bandwidth", " GB/s"},
		{"wrongCount", "Incorrect Values", ""},
		{"tokensPerSecond", "Training Throughput", " tok/s"},
		{"nonFiniteGradientCount", "Non-Finite Gradients", ""},
	}

	seen := make(map[string]bool)

	var out []formattedMetric

	for _, sp := range ordered {
		if v, ok := m[sp.key]; ok {
			seen[sp.key] = true
			out = append(out, formattedMetric{label: sp.label, value: fmt.Sprintf("%v%s", v, sp.unit)})
		}
	}

	for _, k := range slices.Sorted(maps.Keys(m)) {
		if seen[k] || k == "visibleDevices" || k == "coveredDevices" || k == "scriptResult" || k == "ncclExitCode" {
			continue
		}

		out = append(out, formattedMetric{label: k, value: fmt.Sprintf("%v", m[k])})
	}

	return out
}

func stageHeadline(st runner.StageResult) string {
	if st.State == runner.StateFailed || st.State == runner.StateError {
		return cmp.Or(st.Reason, string(st.State))
	}

	if st.State == runner.StatePending || st.State == runner.StateSkipped {
		return cmp.Or(st.Reason, "-")
	}

	m := st.Measurements
	switch {
	case m["peakBusBandwidthGBps"] != nil:
		return fmt.Sprintf("peak %v GB/s (min %v GB/s, wrong=%v)", m["peakBusBandwidthGBps"], m["minimumBusBandwidthGBps"], m["wrongCount"])
	case m["minAchievedTflops"] != nil:
		return fmt.Sprintf("min %v / max %v TFLOP/s (%v failed)", m["minAchievedTflops"], m["maxAchievedTflops"], m["failedGPUCount"])
	case m["eccUncorrectableCount"] != nil:
		return fmt.Sprintf("%v GPUs (%v), %v ECC errors", m["observedGPUCount"], m["gpuArchitecture"], m["eccUncorrectableCount"])
	case m["testCount"] != nil:
		return fmt.Sprintf("%v DCGM tests passed (%v GPUs)", m["testCount"], m["coveredGPUCount"])
	default:
		return cmp.Or(st.Reason, string(st.State))
	}
}

func stageDescription(name string) string {
	switch name {
	case "gpu-inventory":
		return "Verifies visible GPU count, SKU model, driver consistency, and zero uncorrectable ECC errors."
	case "dcgm-level4":
		return "Runs NVIDIA DCGM Level 4 stress diagnostics (memory, power, thermal, PCIe, and NVLink)."
	case "cutlass-gemm":
		return "Sustained concurrent per-GPU GEMM compute soak checking for thermal/clock throttling."
	case "nccl-quick-all-reduce":
		return "Quick intra-node NVLink all-reduce sanity check (8 B to 256 MiB) with data validation."
	case "nccl-all-reduce":
		return "Full intra-node NVLink all-reduce bandwidth sweep (8 B to 16 GiB) with correctness check."
	case "nccl-all-gather":
		return "Full intra-node NVLink all-gather bandwidth sweep (8 B to 16 GiB)."
	case "nccl-alltoall":
		return "Full intra-node NVLink all-to-all (MoE expert-parallel pattern) sweep (8 B to 16 GiB)."
	case "nccl-loopback":
		return "Host/PCIe/socket fallback path check with NVLink P2P and shared memory disabled."
	case "nemotron5-8b":
		return "End-to-end Nemotron-5 8B training burn-in verifying throughput and finite gradients."
	default:
		return ""
	}
}

func meaningfulLogLines(logs []string) []string {
	var out []string

	for _, raw := range logs {
		s := strings.TrimSpace(sanitizeLine(raw))
		if s == "" {
			continue
		}

		// Skip noisy ctr pull progress trees and wide nccl-tests numeric table rows.
		if strings.Contains(s, "├──") || strings.Contains(s, "└──") || strings.Contains(s, "+++") || strings.Contains(s, "----") {
			continue
		}

		if strings.HasPrefix(s, "#") && (strings.Contains(s, "out-of-place") || strings.Contains(s, "(elements)") || s == "#") {
			continue
		}

		// Skip pure numeric nccl-tests data rows (start with byte count + float/uint8)
		fields := strings.Fields(s)
		if len(fields) >= 5 && isDigits(fields[0]) && isDigits(fields[1]) {
			continue
		}

		out = append(out, s)
	}

	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

func wrapText(s string, maxW int) []string {
	if maxW <= 8 || len(s) <= maxW {
		return []string{s}
	}

	words := strings.Fields(s)

	var lines []string

	var cur strings.Builder

	for _, word := range words {
		if cur.Len() > 0 && cur.Len()+1+len(word) > maxW {
			lines = append(lines, cur.String())
			cur.Reset()
		}

		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}

		cur.WriteString(word)
	}

	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}

	return lines
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		return "-"
	}

	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}

	d = d.Round(time.Second)
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	s := int((d % time.Minute) / time.Second)

	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}

	return fmt.Sprintf("%dm%02ds", m, s)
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

func colorStatus(status string) string {
	switch status {
	case "Passed":
		return color.New(color.Bold, color.FgGreen).Sprint("PASSED")
	case "Failed":
		return color.New(color.Bold, color.FgRed).Sprint("FAILED")
	case "Running":
		return color.New(color.Bold, color.FgCyan).Sprint("RUNNING")
	default:
		return color.New(color.Bold, color.FgYellow).Sprint(strings.ToUpper(status))
	}
}

func stateText(st runner.StageState) string {
	switch st {
	case runner.StatePassed:
		return color.New(color.Bold, color.FgGreen).Sprint("PASSED")
	case runner.StateFailed:
		return color.New(color.Bold, color.FgRed).Sprint("FAILED")
	case runner.StateError:
		return color.New(color.Bold, color.FgYellow).Sprint("ERROR")
	case runner.StateRunning, runner.StatePulling:
		return color.New(color.Bold, color.FgCyan).Sprint(strings.ToUpper(string(st)))
	default:
		return color.New(color.FgHiBlack).Sprint(strings.ToUpper(string(st)))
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
		return formatDuration(time.Duration(st.DurationSecs * float64(time.Second)))
	}

	if st.StartedAt != nil && !isTerminalState(st.State) {
		return formatDuration(time.Since(*st.StartedAt))
	}

	return "-"
}

func hostSummary(inv *host.Inventory) string {
	if inv == nil || inv.Hostname == "" {
		return "localhost"
	}

	return inv.Hostname
}

func gpuSummary(inv *host.Inventory, gpuType, devices string) string {
	label := gpuType
	if label == "" || strings.EqualFold(label, "auto") {
		if inv != nil && len(inv.GPUs) > 0 {
			label = shortGPUName(inv.GPUs[0].Name)
		} else {
			label = "GPU"
		}
	}

	if inv == nil || len(inv.GPUs) == 0 {
		return label
	}

	sel, err := inv.SelectedGPUs(devices)
	if err != nil || len(sel) == 0 {
		return fmt.Sprintf("%dx %s", len(inv.GPUs), label)
	}

	if len(sel) == len(inv.GPUs) {
		return fmt.Sprintf("%dx %s", len(sel), label)
	}

	return fmt.Sprintf("%d/%dx %s [%s]", len(sel), len(inv.GPUs), label, devices)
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
