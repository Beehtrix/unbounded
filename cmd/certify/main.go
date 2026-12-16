// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

// Command certify runs Unbounded single-node GPU pre-certification suites
// directly on a local or SSH-attached GPU machine using docker, podman,
// nerdctl, or containerd (ctr), with an interactive TUI and zero Kubernetes
// dependencies.
package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Azure/unbounded/cmd/certify/internal/engine"
	"github.com/Azure/unbounded/cmd/certify/internal/host"
	"github.com/Azure/unbounded/cmd/certify/internal/runner"
	"github.com/Azure/unbounded/cmd/certify/internal/suite"
	"github.com/Azure/unbounded/cmd/certify/internal/tui"
	"github.com/Azure/unbounded/deploy/certification/suites"
	"github.com/Azure/unbounded/internal/version"
)

type runFlags struct {
	suiteRef     string
	gpuType      string
	registry     string
	runtimes     []string
	enable       []string
	stages       []string
	gpus         int
	gpuDevices   string
	enginePref   string
	ctrNamespace string
	outputDir    string
	noTUI        bool
	verbose      bool
	force        bool
	pullAlways   bool
}

func main() {
	cmd := newRootCommand()
	cmd.Version = version.Version + " (commit: " + version.GitCommit + ")"
	cmd.CompletionOptions.DisableDefaultCmd = true

	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	var flags runFlags

	root := &cobra.Command{
		Use:   "certify",
		Short: "Run Unbounded single-node GPU pre-certification suites locally with an interactive TUI",
		Long: "certify is a standalone single-node GPU pre-certification tool. It embeds all\n" +
			"Unbounded certification suites and scripts in one binary and runs them locally\n" +
			"via docker, podman, nerdctl, or containerd (ctr) with zero Kubernetes dependencies.\n\n" +
			"Examples:\n" +
			"  # Interactive TUI (configure suite, GPU type, GPU count, and target devices)\n" +
			"  certify\n\n" +
			"  # Pre-certify a 4-GPU NVIDIA GB200 node\n" +
			"  certify run --suite gpu-burnin --gpu-type gb200 --gpus 4\n\n" +
			"  # Quick health check on an 8-GPU NVIDIA B200 or H100 node\n" +
			"  certify run --suite gpu-recurring --gpu-type b200 --gpus 8\n\n" +
			"  # List supported GPU hardware profiles\n" +
			"  certify profiles",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeRun(cmd, &flags, true)
		},
	}

	bindRunFlags(root, &flags)
	root.AddCommand(
		newRunCommand(),
		newListCommand(),
		newProfilesCommand(),
		newInspectCommand(),
		newStatusCommand(),
	)

	return root
}

func newRunCommand() *cobra.Command {
	var flags runFlags

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a single-node GPU pre-certification suite",
		Example: "  certify run --suite gpu-burnin --gpu-type gb200 --gpus 4\n" +
			"  certify run --suite gpu-recurring --gpu-type b200 --gpus 8\n" +
			"  certify run --suite gpu-recurring --gpu-type gb200 --gpus 2 --gpu-devices 2,3 --no-tui",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeRun(cmd, &flags, false)
		},
	}

	bindRunFlags(cmd, &flags)

	return cmd
}

func bindRunFlags(cmd *cobra.Command, f *runFlags) {
	cmd.Flags().StringVarP(&f.suiteRef, "suite", "s", "", "Single-node suite name (gpu-recurring, gpu-burnin, gpu-extended) or path to a suite YAML file")
	cmd.Flags().StringVar(&f.gpuType, "gpu-type", "auto", "GPU SKU profile: auto, gb300, gb200, b300, b200, h200, h100, a100, l40s, l40, rtxpro6000")
	cmd.Flags().IntVar(&f.gpus, "gpus", 0, "Expected GPU count on this node (e.g. 4 for GB200, 8 for B200/H100; defaults to --gpu-type profile or detected GPUs)")
	cmd.Flags().StringVar(&f.gpuDevices, "gpu-devices", "all", "GPU devices to test: 'all' or comma-separated indices/UUIDs (e.g. 0,2,3)")
	cmd.Flags().StringVar(&f.registry, "registry", "", "Rewrite image registry prefix (e.g. myacr.azurecr.io/mirror)")
	cmd.Flags().StringArrayVar(&f.runtimes, "runtime", nil, "Override runtime image (name=image@sha256:..., repeatable)")
	cmd.Flags().StringArrayVar(&f.enable, "enable", nil, "Enable optional suite requirements (e.g. certification-storage, repeatable)")
	cmd.Flags().StringArrayVar(&f.stages, "stage", nil, "Run only specific stage name(s) (comma-separated or repeatable)")
	cmd.Flags().StringVar(&f.enginePref, "engine", "auto", "Container runtime: auto, docker, podman, nerdctl, or ctr")
	cmd.Flags().StringVar(&f.ctrNamespace, "containerd-namespace", "k8s.io", "containerd namespace when using --engine=ctr")
	cmd.Flags().StringVarP(&f.outputDir, "output-dir", "o", "", "Directory to write summary.json, stage logs, and results (default: ./certify-<timestamp>)")
	cmd.Flags().BoolVar(&f.noTUI, "no-tui", false, "Disable interactive TUI and stream plain text progress")
	cmd.Flags().BoolVarP(&f.verbose, "verbose", "v", false, "Stream full container logs in --no-tui mode")
	cmd.Flags().BoolVar(&f.force, "force", false, "Run even if active GPU compute processes are detected on selected GPUs")
	cmd.Flags().BoolVar(&f.pullAlways, "pull-always", false, "Always pull stage images even if present in local cache")
}

func executeRun(cmd *cobra.Command, f *runFlags, allowInteractivePick bool) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	eng, err := engine.Detect(f.enginePref, f.ctrNamespace)
	if err != nil {
		return err
	}

	inv, invErr := host.Detect(ctx)
	if invErr != nil {
		_, _ = fmt.Fprintf(os.Stderr, "warning: host GPU detection failed: %v\n", invErr)
	}

	useTUI := !f.noTUI && tui.IsTTY(os.Stdin) && tui.IsTTY(os.Stdout)
	gpusSet := cmd.Flags().Changed("gpus")

	suiteRef := strings.TrimSpace(f.suiteRef)
	if suiteRef == "" {
		if allowInteractivePick && useTUI {
			choices, cErr := buildSuiteChoices(true)
			if cErr != nil {
				return cErr
			}

			picked, pErr := tui.ConfigureAndSelect(choices, inv, eng.Name(), tui.LaunchConfig{
				Suite:      f.suiteRef,
				GPUType:    f.gpuType,
				GPUs:       f.gpus,
				GPUsSet:    gpusSet,
				GPUDevices: f.gpuDevices,
			})
			if pErr != nil {
				return pErr
			}

			suiteRef = picked.Suite
			f.gpuType = picked.GPUType
			f.gpus = picked.GPUs
			gpusSet = picked.GPUsSet
			f.gpuDevices = picked.GPUDevices
		} else {
			return fmt.Errorf("--suite is required in non-interactive mode (example: `certify run --suite gpu-burnin --gpu-type gb200 --gpus 4`)")
		}
	}

	// Resolve GPU hardware profile (--gpu-type) and default GPU count.
	resolvedType, productRegex, defaultGPUs, err := resolveGPUProfile(f.gpuType, inv)
	if err != nil {
		return err
	}

	effectiveGPUs := f.gpus
	effectiveGPUsSet := gpusSet

	if !effectiveGPUsSet && defaultGPUs > 0 {
		effectiveGPUs = defaultGPUs
		// Only pin EXPECTED_GPU_COUNT to the SKU default when targeting "all" devices;
		// when targeting a manual subset (e.g. --gpu-devices 2,3), let runner align to selected count.
		if strings.TrimSpace(f.gpuDevices) == "" || strings.EqualFold(strings.TrimSpace(f.gpuDevices), "all") {
			effectiveGPUsSet = true
		}
	}

	compiled, err := suite.Load(suiteRef, suite.LoadOptions{
		Registry:     f.registry,
		Runtimes:     f.runtimes,
		Enable:       f.enable,
		GPUType:      resolvedType,
		ProductRegex: productRegex,
		GPUs:         effectiveGPUs,
		GPUsSet:      effectiveGPUsSet,
		StageFilter:  f.stages,
	})
	if err != nil {
		return err
	}

	if !compiled.IsSingleNode() {
		return fmt.Errorf("suite %q requires %d nodes (multi-node fabric qualification); `certify` is for single-node GPU pre-certification only",
			compiled.Name, compiled.Participants)
	}

	// Active-GPU safety guard: never collide with live workloads on selected GPUs
	// unless the operator explicitly passes --force.
	if inv != nil && !f.force {
		busy, bErr := inv.BusyAppsForSelection(f.gpuDevices)
		if bErr != nil {
			return bErr
		}

		if len(busy) > 0 {
			var lines []string

			for _, app := range busy {
				lines = append(lines, fmt.Sprintf("  - GPU %d (%s): pid %d (%s, %d MiB)",
					app.GPUIndex, app.GPUUUID, app.PID, app.ProcessName, app.UsedMemMiB))
			}

			hint := "Pass --force to run anyway"
			if idle := inv.IdleDeviceSpec(); idle != "" {
				hint += fmt.Sprintf(", or target idle GPUs with --gpu-devices %s", idle)
			}

			return fmt.Errorf("active GPU workload(s) detected on selected GPUs:\n%s\n%s",
				strings.Join(lines, "\n"), hint)
		}
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var onEvent func(runner.Event)

	var dash *tui.Dashboard

	if useTUI {
		dash = tui.NewDashboard(compiled, inv, eng.Name(), resolvedType, f.gpuDevices, cancelRun)
		if startErr := dash.Start(); startErr != nil {
			useTUI = false
		} else {
			onEvent = dash.HandleEvent
		}
	}

	if !useTUI {
		rep := tui.NewPlainReporter(cmd.OutOrStdout(), f.verbose)
		onEvent = rep.HandleEvent

		if _, wErr := fmt.Fprintf(cmd.OutOrStdout(), "Single-node GPU pre-certification: suite=%s (%d stages) host=%s gpu-type=%s gpus=%d devices=%s engine=%s\n",
			compiled.Name, len(compiled.Stages), cmp.Or(hostName(inv), "localhost"),
			cmp.Or(resolvedType, "auto"), compiled.ExpectedGPUs, cmp.Or(f.gpuDevices, "all"), eng.Name()); wErr != nil {
			return wErr
		}
	}

	summary, runErr := runner.Run(runCtx, runner.Options{
		Suite:           compiled,
		Engine:          eng,
		Inventory:       inv,
		GPUType:         resolvedType,
		ExplicitGPUsSet: effectiveGPUsSet,
		GPUDevices:      f.gpuDevices,
		OutputDir:       f.outputDir,
		PullAlways:      f.pullAlways,
		OnEvent:         onEvent,
	})

	if dash != nil {
		finalStatus := "Finished"
		if summary != nil {
			finalStatus = summary.Status
		} else if runErr != nil {
			finalStatus = "Failed"
		}

		dash.MarkFinished(finalStatus)
		dash.WaitUntilExit(ctx)
		dash.Stop()
	}

	if summary != nil {
		tui.RenderSummary(cmd.OutOrStdout(), summary)
	}

	if runErr != nil {
		return runErr
	}

	if summary != nil && summary.Status != "Passed" {
		return fmt.Errorf("single-node pre-certification suite %s finished with status %s (artifacts: %s)",
			summary.SuiteName, summary.Status, summary.OutputDir)
	}

	return nil
}

func resolveGPUProfile(rawType string, inv *host.Inventory) (string, string, int, error) {
	norm := strings.ToLower(strings.TrimSpace(rawType))
	if norm == "" || norm == "auto" {
		if p, ok := inv.DetectProfile(); ok {
			return p.Type, p.ProductRegex, p.DefaultGPUs, nil
		}

		return "", "", 0, nil
	}

	p, err := host.LookupProfile(norm)
	if err != nil {
		return "", "", 0, err
	}

	return p.Type, p.ProductRegex, p.DefaultGPUs, nil
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List embedded single-node GPU pre-certification suites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			choices, err := buildSuiteChoices(true)
			if err != nil {
				return err
			}

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "SUITE\tSTAGES\tESTIMATE\tDESCRIPTION"); err != nil {
				return err
			}

			for _, c := range choices {
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", c.Name, len(c.Stages), c.Estimate, c.Summary); err != nil {
					return err
				}
			}

			return tw.Flush()
		},
	}
}

func newProfilesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "profiles",
		Short: "List supported single-node GPU hardware types and default GPU counts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "GPU TYPE\tDEFAULT GPUS\tARCH\tINTERCONNECT\tEXAMPLE COMMAND"); err != nil {
				return err
			}

			for _, p := range host.Profiles {
				ex := fmt.Sprintf("certify run --suite gpu-burnin --gpu-type %s --gpus %d", p.Type, p.DefaultGPUs)
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", p.Type, p.DefaultGPUs, p.HostArch, p.Interconnect, ex); err != nil {
					return err
				}
			}

			return tw.Flush()
		},
	}
}

func newInspectCommand() *cobra.Command {
	var (
		suiteRef string
		gpuType  string
		registry string
		runtimes []string
		enable   []string
		stages   []string
		gpus     int
	)

	cmd := &cobra.Command{
		Use:   "inspect",
		Short: "Preview compiled stages, GPU config, and resolved images for a suite",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedType, productRegex, defaultGPUs, err := resolveGPUProfile(gpuType, nil)
			if err != nil {
				return err
			}

			gpusSet := cmd.Flags().Changed("gpus")
			effectiveGPUs := gpus

			if !gpusSet && defaultGPUs > 0 {
				effectiveGPUs = defaultGPUs
				gpusSet = true
			}

			compiled, err := suite.Load(suiteRef, suite.LoadOptions{
				Registry:     registry,
				Runtimes:     runtimes,
				Enable:       enable,
				GPUType:      resolvedType,
				ProductRegex: productRegex,
				GPUs:         effectiveGPUs,
				GPUsSet:      gpusSet,
				StageFilter:  stages,
			})
			if err != nil {
				return err
			}

			scope := "single-node"
			if !compiled.IsSingleNode() {
				scope = fmt.Sprintf("multi-node (%d participants)", compiled.Participants)
			}

			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "Suite:    %s (%s)\nScope:    %s\nGPU Type: %s (expected GPUs: %d)\nSource:   %s\n\n",
				compiled.Name, compiled.DisplayName, scope, cmp.Or(resolvedType, "auto"), compiled.ExpectedGPUs, compiled.Source); err != nil {
				return err
			}

			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "STAGE\tPHASE\tGPUS\tTIMEOUT\tIMAGE"); err != nil {
				return err
			}

			for _, st := range compiled.Stages {
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", st.Name, cmp.Or(st.Phase, "-"), st.GPUs, st.Timeout, st.Image); err != nil {
					return err
				}
			}

			return tw.Flush()
		},
	}

	cmd.Flags().StringVarP(&suiteRef, "suite", "s", "gpu-recurring", "Embedded suite name or path to a suite YAML file")
	cmd.Flags().StringVar(&gpuType, "gpu-type", "auto", "GPU SKU profile (e.g. gb200, b200, h100)")
	cmd.Flags().StringVar(&registry, "registry", "", "Rewrite image registry prefix")
	cmd.Flags().StringArrayVar(&runtimes, "runtime", nil, "Override runtime image (name=image)")
	cmd.Flags().StringArrayVar(&enable, "enable", nil, "Enable optional suite requirements")
	cmd.Flags().StringArrayVar(&stages, "stage", nil, "Filter to specific stage name(s)")
	cmd.Flags().IntVar(&gpus, "gpus", 0, "Override expected GPU count")

	return cmd
}

func newStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status <output-dir>",
		Short: "Display the single-node pre-certification scorecard for an active or completed run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			summary, err := runner.LoadSummary(args[0])
			if err != nil {
				return err
			}

			tui.RenderSummary(cmd.OutOrStdout(), summary)

			return nil
		},
	}
}

func buildSuiteChoices(singleNodeOnly bool) ([]tui.SuiteChoice, error) {
	names, err := suites.List()
	if err != nil {
		return nil, err
	}

	// Present single-node suites in practical operator order: quick -> burn-in -> extended.
	preferredOrder := map[string]int{
		"gpu-recurring": 1,
		"gpu-burnin":    2,
		"gpu-extended":  3,
		"gpu-fabric":    4,
	}

	ordered := make([]string, len(names))
	copy(ordered, names)

	for i := range ordered {
		for j := i + 1; j < len(ordered); j++ {
			oi := cmp.Or(preferredOrder[ordered[i]], 99)
			oj := cmp.Or(preferredOrder[ordered[j]], 99)

			if oj < oi {
				ordered[i], ordered[j] = ordered[j], ordered[i]
			}
		}
	}

	choices := make([]tui.SuiteChoice, 0, len(ordered))

	for _, name := range ordered {
		compiled, cErr := suite.Load(name, suite.LoadOptions{})
		if cErr != nil {
			continue
		}

		if singleNodeOnly && !compiled.IsSingleNode() {
			continue
		}

		stageNames := make([]string, len(compiled.Stages))
		for i, st := range compiled.Stages {
			stageNames[i] = st.Name
		}

		est, desc := suiteMetadata(name, compiled.DisplayName)
		choices = append(choices, tui.SuiteChoice{
			Name:        name,
			DisplayName: compiled.DisplayName,
			Estimate:    est,
			Summary:     desc,
			Stages:      stageNames,
		})
	}

	return choices, nil
}

func suiteMetadata(name, fallback string) (string, string) {
	switch name {
	case "gpu-recurring":
		return "~1m", "Quick single-node sanity check: GPU inventory, ECC health, and fast intra-node NCCL all-reduce."
	case "gpu-burnin":
		return "~1.5h", "Full single-node pre-certification burn-in: inventory, DCGM Level 4 stress, 30m GEMM soak, and 16 GiB NCCL sweeps."
	case "gpu-extended":
		return "~3h", "Extended single-node hardware qualification: preflight, BF16/FP8 GEMM, determinism, nvbandwidth, NCCL, STREAM, FIO, and HBM checks."
	default:
		return "-", fallback
	}
}

func hostName(inv *host.Inventory) string {
	if inv == nil {
		return ""
	}

	return inv.Hostname
}
