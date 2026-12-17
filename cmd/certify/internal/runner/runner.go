// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

// Package runner executes a compiled certification suite locally via a
// container engine, persists logs/results/summary.json, and emits live events
// for TUI or console rendering.
package runner

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Azure/unbounded/cmd/certify/internal/engine"
	"github.com/Azure/unbounded/cmd/certify/internal/host"
	"github.com/Azure/unbounded/cmd/certify/internal/suite"
	"github.com/Azure/unbounded/deploy/certification/suites"
)

// StageState represents the lifecycle phase of a local certification stage.
type StageState string

const (
	StatePending StageState = "Pending"
	StatePulling StageState = "Pulling"
	StateRunning StageState = "Running"
	StatePassed  StageState = "Passed"
	StateFailed  StageState = "Failed"
	StateError   StageState = "Error"
	StateSkipped StageState = "Skipped"
)

// StageResult captures the persisted outcome of one stage.
type StageResult struct {
	Name         string                  `json:"name"`
	Phase        string                  `json:"phase,omitempty"`
	DisplayName  string                  `json:"displayName"`
	Image        string                  `json:"image"`
	State        StageState              `json:"state"`
	Verdict      string                  `json:"verdict,omitempty"`
	Reason       string                  `json:"reason,omitempty"`
	ExitCode     *int                    `json:"exitCode,omitempty"`
	Optional     bool                    `json:"optional,omitempty"`
	StartedAt    *time.Time              `json:"startedAt,omitempty"`
	FinishedAt   *time.Time              `json:"finishedAt,omitempty"`
	DurationSecs float64                 `json:"durationSeconds,omitempty"`
	Measurements map[string]any          `json:"measurements,omitempty"`
	Assertions   []suite.AssertionResult `json:"assertions,omitempty"`
	LogFile      string                  `json:"logFile,omitempty"`
}

// Summary is persisted continuously to <output-dir>/summary.json so operators
// can inspect detached runs with `certify status <output-dir>`.
type Summary struct {
	RunID        string        `json:"runID"`
	Mode         string        `json:"mode"` // single-node
	SuiteName    string        `json:"suiteName"`
	Source       string        `json:"source"`
	Hostname     string        `json:"hostname"`
	Engine       string        `json:"engine"`
	GPUType      string        `json:"gpuType,omitempty"`
	ExpectedGPUs int           `json:"expectedGPUs,omitempty"`
	GPUDevices   string        `json:"gpuDevices"`
	GPUs         []host.GPU    `json:"gpus,omitempty"`
	Status       string        `json:"status"` // Running, Passed, Failed, Canceled
	StartedAt    time.Time     `json:"startedAt"`
	FinishedAt   *time.Time    `json:"finishedAt,omitempty"`
	OutputDir    string        `json:"outputDir"`
	Stages       []StageResult `json:"stages"`
}

// EventKind categorizes live execution callbacks.
type EventKind string

const (
	EventStageState EventKind = "stage-state"
	EventLogLine    EventKind = "log-line"
	EventStageDone  EventKind = "stage-done"
	EventRunDone    EventKind = "run-done"
)

// Event delivers real-time progress to the TUI or plain console reporter.
type Event struct {
	Kind       EventKind
	StageIndex int
	StageName  string
	State      StageState
	Line       string
	Result     *StageResult
	Summary    *Summary
}

// Options controls a local single-node certification run.
type Options struct {
	Suite           *suite.CompiledSuite
	Engine          engine.Engine
	Inventory       *host.Inventory
	GPUType         string
	ExplicitGPUsSet bool
	GPUDevices      string
	OutputDir       string
	PullAlways      bool
	OnEvent         func(Event)
}

// Run executes every stage in opts.Suite sequentially (honoring dependsOn
// conditions), writes artifacts into opts.OutputDir, and returns the final
// Summary.
func Run(ctx context.Context, opts Options) (*Summary, error) {
	if opts.Suite == nil {
		return nil, fmt.Errorf("suite is required")
	}

	if opts.Engine == nil {
		return nil, fmt.Errorf("container engine is required")
	}

	now := time.Now().UTC()
	runID := fmt.Sprintf("certify-%s", now.Format("20060102-150405"))

	outDir := opts.OutputDir
	if outDir == "" {
		outDir = filepath.Join(".", runID)
	}

	absOut, err := filepath.Abs(outDir)
	if err == nil {
		outDir = absOut
	}

	logsDir := filepath.Join(outDir, "logs")
	resultsRoot := filepath.Join(outDir, "results")

	for _, dir := range []string{outDir, logsDir, resultsRoot} {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return nil, fmt.Errorf("create output directory %s: %w", dir, mkErr)
		}
	}

	scriptsDir := opts.Suite.ScriptsDir
	if scriptsDir == "" {
		scriptsDir = filepath.Join(outDir, "scripts")
		if extErr := suites.ExtractScripts(scriptsDir); extErr != nil {
			return nil, fmt.Errorf("extract embedded scripts: %w", extErr)
		}
	}

	hostname := "localhost"

	var selectedGPUs []host.GPU

	if opts.Inventory != nil {
		hostname = cmp.Or(opts.Inventory.Hostname, hostname)

		sel, selErr := opts.Inventory.SelectedGPUs(opts.GPUDevices)
		if selErr == nil {
			selectedGPUs = sel
		}
	}

	summary := &Summary{
		RunID:        runID,
		Mode:         "single-node",
		SuiteName:    opts.Suite.Name,
		Source:       opts.Suite.Source,
		Hostname:     hostname,
		Engine:       opts.Engine.Name(),
		GPUType:      cmp.Or(opts.GPUType, opts.Suite.GPUType),
		ExpectedGPUs: opts.Suite.ExpectedGPUs,
		GPUDevices:   cmp.Or(opts.GPUDevices, "all"),
		GPUs:         selectedGPUs,
		Status:       "Running",
		StartedAt:    now,
		OutputDir:    outDir,
		Stages:       make([]StageResult, len(opts.Suite.Stages)),
	}

	for i, st := range opts.Suite.Stages {
		summary.Stages[i] = StageResult{
			Name:        st.Name,
			Phase:       st.Phase,
			DisplayName: st.DisplayName,
			Image:       st.Image,
			State:       StatePending,
			Optional:    st.Optional,
			LogFile:     filepath.Join(logsDir, st.Name+".log"),
		}
	}

	if err := WriteSummary(outDir, summary); err != nil {
		return nil, err
	}

	emit := func(ev Event) {
		if opts.OnEvent != nil {
			opts.OnEvent(ev)
		}
	}

	stateByName := make(map[string]StageState, len(opts.Suite.Stages))
	pulledImages := make(map[string]bool)

	for i, st := range opts.Suite.Stages {
		if ctx.Err() != nil {
			summary.Stages[i].State = StateSkipped
			summary.Stages[i].Reason = "Canceled"
			stateByName[st.Name] = StateSkipped
			emit(Event{Kind: EventStageDone, StageIndex: i, StageName: st.Name, State: StateSkipped, Result: &summary.Stages[i]})

			continue
		}

		if skipReason := checkDependencies(st.DependsOn, stateByName); skipReason != "" {
			summary.Stages[i].State = StateSkipped
			summary.Stages[i].Reason = skipReason
			stateByName[st.Name] = StateSkipped
			_ = WriteSummary(outDir, summary) //nolint:errcheck // best-effort progress persistence
			emit(Event{Kind: EventStageDone, StageIndex: i, StageName: st.Name, State: StateSkipped, Result: &summary.Stages[i]})

			continue
		}

		res := executeStage(ctx, i, st, runID, hostname, scriptsDir, resultsRoot, logsDir, selectedGPUs, opts, pulledImages, emit)
		summary.Stages[i] = res
		stateByName[st.Name] = res.State

		if wErr := WriteSummary(outDir, summary); wErr != nil {
			return summary, wErr
		}

		emit(Event{Kind: EventStageDone, StageIndex: i, StageName: st.Name, State: res.State, Result: &summary.Stages[i]})
	}

	finished := time.Now().UTC()
	summary.FinishedAt = &finished
	summary.Status = computeOverallStatus(ctx, summary.Stages)

	if err := WriteSummary(outDir, summary); err != nil {
		return summary, err
	}

	emit(Event{Kind: EventRunDone, Summary: summary})

	return summary, nil
}

func executeStage(
	ctx context.Context,
	index int,
	st suite.CompiledStage,
	runID, hostname, scriptsDir, resultsRoot, logsDir string,
	selectedGPUs []host.GPU,
	opts Options,
	pulledImages map[string]bool,
	emit func(Event),
) StageResult {
	started := time.Now().UTC()
	logPath := filepath.Join(logsDir, st.Name+".log")
	stageResultsDir := filepath.Join(resultsRoot, st.Name)

	res := StageResult{
		Name:        st.Name,
		Phase:       st.Phase,
		DisplayName: st.DisplayName,
		Image:       st.Image,
		State:       StatePending,
		Optional:    st.Optional,
		StartedAt:   &started,
		LogFile:     logPath,
	}

	if err := os.MkdirAll(stageResultsDir, 0o755); err != nil {
		return failStageError(res, fmt.Sprintf("create results dir: %v", err))
	}

	logFile, err := os.Create(logPath)
	if err != nil {
		return failStageError(res, fmt.Sprintf("create log file: %v", err))
	}

	defer func() {
		_ = logFile.Close() //nolint:errcheck // best-effort close of stage log file
	}()

	lw := newLineEmitter(logFile, func(line string) {
		emit(Event{Kind: EventLogLine, StageIndex: index, StageName: st.Name, Line: line})
	})

	// 1. Ensure image is available locally (pull if missing or --pull-always).
	needPull := opts.PullAlways
	if !needPull && !pulledImages[st.Image] {
		has, hasErr := opts.Engine.HasImage(ctx, st.Image)
		needPull = hasErr != nil || !has
	}

	if needPull {
		res.State = StatePulling
		emit(Event{Kind: EventStageState, StageIndex: index, StageName: st.Name, State: StatePulling})
		lw.EmitSystem(fmt.Sprintf("pulling image %s via %s...", st.Image, opts.Engine.Name()))

		if pullErr := opts.Engine.PullImage(ctx, st.Image, lw); pullErr != nil {
			lw.Flush()

			return failStageError(res, fmt.Sprintf("pull image failed: %v", pullErr))
		}
	} else {
		lw.EmitSystem(fmt.Sprintf("using cached image %s", st.Image))
	}

	pulledImages[st.Image] = true

	// 2. Run container with stage timeout.
	res.State = StateRunning
	emit(Event{Kind: EventStageState, StageIndex: index, StageName: st.Name, State: StateRunning})

	stageCtx := ctx

	var cancel context.CancelFunc

	if st.Timeout > 0 {
		stageCtx, cancel = context.WithTimeout(ctx, st.Timeout)
		defer cancel()
	}

	env := make(map[string]string, len(st.Env)+8)
	maps.Copy(env, st.Env)
	env["CERTIFICATION_RESULTS_DIR"] = "/results"
	env["CERTIFICATION_RUN_NAME"] = runID

	if _, exists := env["CERTIFICATION_STAGE_NAME"]; !exists {
		env["CERTIFICATION_STAGE_NAME"] = st.Name
	}

	env["CERTIFICATION_NODE_NAME"] = hostname
	env["CERTIFICATION_PARTICIPANT_INDEX"] = "0"
	env["CERTIFICATION_PARTICIPANT_COUNT"] = "1"
	env["CERTIFICATION_PARTICIPANT_ROLE"] = "Candidate"

	gpuCount := st.GPUs
	stageGPUDevices := cmp.Or(opts.GPUDevices, "all")

	if st.GPUs == 1 {
		// Single-device stages (e.g. r16-gpu-one-device) must only expose one GPU.
		if len(selectedGPUs) > 0 {
			stageGPUDevices = fmt.Sprintf("%d", selectedGPUs[0].Index)
		} else if !strings.EqualFold(stageGPUDevices, "all") {
			if first, _, ok := strings.Cut(stageGPUDevices, ","); ok {
				stageGPUDevices = strings.TrimSpace(first)
			}
		} else {
			stageGPUDevices = "0"
		}
	} else if !opts.ExplicitGPUsSet && len(selectedGPUs) > 0 && st.GPUs > 0 {
		// When --gpus was not explicitly pinned, align expected GPU count with
		// the selected host GPUs (e.g. 4 GPUs on GB200 or a 2-GPU subset).
		gpuCount = len(selectedGPUs)
	}

	if gpuCount > 0 {
		if _, exists := env["EXPECTED_GPU_COUNT"]; !exists {
			env["EXPECTED_GPU_COUNT"] = fmt.Sprintf("%d", gpuCount)
		}
	}

	mounts := []engine.Mount{
		{Source: scriptsDir, Target: "/certification/scripts", ReadOnly: true},
		{Source: stageResultsDir, Target: "/results", ReadOnly: false},
	}

	for _, hp := range st.Security.HostPaths {
		mounts = append(mounts, engine.Mount{
			Source:   hp.Path,
			Target:   hp.MountPath,
			ReadOnly: hp.ReadOnly,
		})
	}

	containerID := fmt.Sprintf("%s-%s-%d", runID, st.Name, time.Now().UnixNano()%100000)

	spec := engine.RunSpec{
		ContainerID: containerID,
		Image:       st.Image,
		Command:     st.Command,
		Args:        st.Args,
		Env:         env,
		Mounts:      mounts,
		GPUs:        gpuCount,
		GPUDevices:  stageGPUDevices,
		Privileged:  st.Security.Privileged,
		HostNetwork: st.Security.HostNetwork,
		IPCLock:     st.Security.IPCLock,
	}

	exitCode, runErr := opts.Engine.RunContainer(stageCtx, spec, lw)
	lw.Flush()

	// Surface tail of stage artifact logs (e.g. /results/artifacts/nccl-*.log)
	// in live TUI events when scripts write detailed tables to artifacts/.
	emitArtifactLogs(filepath.Join(stageResultsDir, "artifacts"), func(line string) {
		emit(Event{Kind: EventLogLine, StageIndex: index, StageName: st.Name, Line: line})
	})

	finished := time.Now().UTC()
	res.FinishedAt = &finished
	res.DurationSecs = finished.Sub(started).Seconds()
	res.ExitCode = &exitCode

	// 3. Collect canonical /results artifacts (verdict, reason, measurements.json).
	res.Verdict = readTrimmed(filepath.Join(stageResultsDir, "verdict"))
	res.Reason = readTrimmed(filepath.Join(stageResultsDir, "reason"))

	if rawMeas, rErr := os.ReadFile(filepath.Join(stageResultsDir, "measurements.json")); rErr == nil {
		if parsed, pErr := suite.ParseMeasurements(rawMeas); pErr == nil {
			res.Measurements = parsed
		}
	}

	// 4. Evaluate typed assertions & determine final stage state.
	if runErr != nil && errors.Is(stageCtx.Err(), context.DeadlineExceeded) {
		res.State = StateError
		res.Reason = cmp.Or(res.Reason, "StageTimedOut")

		return res
	}

	if runErr != nil && errors.Is(ctx.Err(), context.Canceled) {
		res.State = StateError
		res.Reason = "Canceled"

		return res
	}

	if len(st.Assertions) > 0 && len(res.Measurements) > 0 {
		res.Assertions = suite.EvaluateAssertions(st.Assertions, res.Measurements)
	}

	allAssertionsPass := true

	for _, a := range res.Assertions {
		if !a.Passed {
			allAssertionsPass = false

			break
		}
	}

	switch {
	case strings.EqualFold(res.Verdict, "Inconclusive"):
		res.State = StateError
		res.Reason = cmp.Or(res.Reason, "Inconclusive")
	case strings.EqualFold(res.Verdict, "Fail"):
		res.State = StateFailed
		res.Reason = cmp.Or(res.Reason, "ScriptFailed")
	case exitCode != 0:
		res.State = StateFailed
		res.Reason = cmp.Or(res.Reason, fmt.Sprintf("ExitCode%d", exitCode))
	case !allAssertionsPass:
		res.State = StateFailed
		res.Reason = cmp.Or(res.Reason, "AssertionFailed")
	case runErr != nil:
		res.State = StateError
		res.Reason = cmp.Or(res.Reason, runErr.Error())
	default:
		res.State = StatePassed
		res.Verdict = cmp.Or(res.Verdict, "Pass")
		res.Reason = cmp.Or(res.Reason, "Passed")
	}

	return res
}

func failStageError(res StageResult, reason string) StageResult {
	finished := time.Now().UTC()
	res.FinishedAt = &finished

	if res.StartedAt != nil {
		res.DurationSecs = finished.Sub(*res.StartedAt).Seconds()
	}

	res.State = StateError
	res.Verdict = "Inconclusive"
	res.Reason = reason

	return res
}

func checkDependencies(deps []suite.Dependency, states map[string]StageState) string {
	for _, d := range deps {
		st, ok := states[d.Stage]
		if !ok {
			return fmt.Sprintf("dependency %s did not run", d.Stage)
		}

		switch d.Condition {
		case "Completed":
			if st == StateSkipped || st == StatePending {
				return fmt.Sprintf("dependency %s did not complete (%s)", d.Stage, st)
			}
		default: // "Succeeded"
			if st != StatePassed {
				return fmt.Sprintf("dependency %s did not pass (%s)", d.Stage, st)
			}
		}
	}

	return ""
}

func computeOverallStatus(ctx context.Context, stages []StageResult) string {
	if ctx.Err() != nil {
		return "Canceled"
	}

	for _, s := range stages {
		if s.Optional {
			continue
		}

		if s.State == StateFailed || s.State == StateError {
			return "Failed"
		}
	}

	return "Passed"
}

// WriteSummary atomically writes summary.json inside dir.
func WriteSummary(dir string, summary *Summary) error {
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal summary.json: %w", err)
	}

	raw = append(raw, '\n')
	tmp := filepath.Join(dir, ".summary.json.tmp")
	dst := filepath.Join(dir, "summary.json")

	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}

	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmp, dst, err)
	}

	return nil
}

// LoadSummary reads summary.json from a run output directory (or direct file path).
func LoadSummary(path string) (*Summary, error) {
	target := path
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		target = filepath.Join(path, "summary.json")
	}

	raw, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", target, err)
	}

	var s Summary
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", target, err)
	}

	return &s, nil
}

func readTrimmed(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(raw))
}

func emitArtifactLogs(artifactsDir string, cb func(string)) {
	entries, err := os.ReadDir(artifactsDir)
	if err != nil || len(entries) == 0 {
		return
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}

		raw, rErr := os.ReadFile(filepath.Join(artifactsDir, e.Name()))
		if rErr != nil {
			continue
		}

		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) > 40 {
			lines = lines[len(lines)-40:]
		}

		for _, l := range lines {
			cb(l)
		}
	}
}

// lineEmitter tees container output into both the stage log file and line-by-line
// callbacks for the TUI/console.
type lineEmitter struct {
	mu   sync.Mutex
	file io.Writer
	buf  strings.Builder
	cb   func(string)
}

func newLineEmitter(file io.Writer, cb func(string)) *lineEmitter {
	return &lineEmitter{file: file, cb: cb}
}

func (l *lineEmitter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file != nil {
		if _, err := l.file.Write(p); err != nil {
			return 0, err
		}
	}

	scanner := bufio.NewScanner(strings.NewReader(l.buf.String() + string(p)))
	l.buf.Reset()

	// Preserve trailing partial line without newline.
	text := string(p)
	hasTrailingNewline := strings.HasSuffix(text, "\n") || strings.HasSuffix(text, "\r")

	var lines []string

	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}

	if !hasTrailingNewline && len(lines) > 0 {
		l.buf.WriteString(lines[len(lines)-1])
		lines = lines[:len(lines)-1]
	}

	for _, line := range lines {
		if l.cb != nil {
			l.cb(line)
		}
	}

	return len(p), nil
}

func (l *lineEmitter) EmitSystem(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	line := "[certify] " + msg
	if l.file != nil {
		_, _ = io.WriteString(l.file, line+"\n") //nolint:errcheck // best-effort diagnostic log line
	}

	if l.cb != nil {
		l.cb(line)
	}
}

func (l *lineEmitter) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.buf.Len() > 0 {
		if l.cb != nil {
			l.cb(l.buf.String())
		}

		l.buf.Reset()
	}
}
