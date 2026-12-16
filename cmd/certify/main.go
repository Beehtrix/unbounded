// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

// Command certify runs Unbounded GPU certification suites directly on a local
// or SSH-attached GPU machine using docker, podman, nerdctl, or containerd
// (ctr), with an interactive TUI and zero Kubernetes dependencies.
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
		Short: "Run Unbounded GPU certification suites locally with an interactive TUI",
		Long: "certify embeds all Unbounded GPU certification suites and scripts in a single\n" +
			"binary and runs them locally via docker, podman, nerdctl, or containerd (ctr).\n\n" +
			"Run `certify` with no arguments on a TTY to pick a suite interactively, or use\n" +
			"`certify run --suite gpu-recurring` for direct / SSH / detached execution.",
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
		newInspectCommand(),
		newStatusCommand(),
	)

	return root
}

func newRunCommand() *cobra.Command {
	var flags runFlags

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a certification suite locally",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeRun(cmd, &flags, false)
		},
	}

	bindRunFlags(cmd, &flags)

	return cmd
}

func bindRunFlags(cmd *cobra.Command, f *runFlags) {
	cmd.Flags().StringVarP(&f.suiteRef, "suite", "s", "", "Embedded suite name (e.g. gpu-recurring, gpu-burnin) or path to a suite YAML file")
	cmd.Flags().StringVar(&f.registry, "registry", "", "Rewrite image registry prefix (e.g. myacr.azurecr.io/mirror)")
	cmd.Flags().StringArrayVar(&f.runtimes, "runtime", nil, "Override runtime image (name=image@sha256:..., repeatable)")
	cmd.Flags().StringArrayVar(&f.enable, "enable", nil, "Enable optional suite requirements (e.g. certification-storage, repeatable)")
	cmd.Flags().StringArrayVar(&f.stages, "stage", nil, "Run only specific stage name(s) (comma-separated or repeatable)")
	cmd.Flags().IntVar(&f.gpus, "gpus", 0, "Override expected GPU count per stage (defaults to detected selected GPUs)")
	cmd.Flags().StringVar(&f.gpuDevices, "gpu-devices", "all", "GPU devices to test: 'all' or comma-separated indices/UUIDs (e.g. 0,2,3)")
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

	suiteRef := strings.TrimSpace(f.suiteRef)
	if suiteRef == "" {
		if allowInteractivePick && useTUI {
			choices, cErr := buildSuiteChoices()
			if cErr != nil {
				return cErr
			}

			picked, pErr := tui.SelectSuite(choices, inv, eng.Name(), f.gpuDevices)
			if pErr != nil {
				return pErr
			}

			suiteRef = picked
		} else {
			return fmt.Errorf("--suite is required in non-interactive mode (run `certify list` to see embedded suites)")
		}
	}

	compiled, err := suite.Load(suiteRef, suite.LoadOptions{
		Registry:    f.registry,
		Runtimes:    f.runtimes,
		Enable:      f.enable,
		GPUs:        f.gpus,
		GPUsSet:     cmd.Flags().Changed("gpus"),
		StageFilter: f.stages,
	})
	if err != nil {
		return err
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
		dash = tui.NewDashboard(compiled, inv, eng.Name(), f.gpuDevices, cancelRun)
		if startErr := dash.Start(); startErr != nil {
			useTUI = false
		} else {
			onEvent = dash.HandleEvent
		}
	}

	if !useTUI {
		rep := tui.NewPlainReporter(cmd.OutOrStdout(), f.verbose)
		onEvent = rep.HandleEvent

		if _, wErr := fmt.Fprintf(cmd.OutOrStdout(), "Running suite %s (%d stages) on %s via %s (gpu-devices=%s)\n",
			compiled.Name, len(compiled.Stages), cmp.Or(hostName(inv), "localhost"), eng.Name(), cmp.Or(f.gpuDevices, "all")); wErr != nil {
			return wErr
		}
	}

	summary, runErr := runner.Run(runCtx, runner.Options{
		Suite:      compiled,
		Engine:     eng,
		Inventory:  inv,
		GPUDevices: f.gpuDevices,
		OutputDir:  f.outputDir,
		PullAlways: f.pullAlways,
		OnEvent:    onEvent,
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
		return fmt.Errorf("certification suite %s finished with status %s (artifacts: %s)",
			summary.SuiteName, summary.Status, summary.OutputDir)
	}

	return nil
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List embedded certification suites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			choices, err := buildSuiteChoices()
			if err != nil {
				return err
			}

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "SUITE\tSTAGES\tDISPLAY NAME"); err != nil {
				return err
			}

			for _, c := range choices {
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\n", c.Name, len(c.Stages), c.DisplayName); err != nil {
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
		registry string
		runtimes []string
		enable   []string
		stages   []string
		gpus     int
	)

	cmd := &cobra.Command{
		Use:   "inspect",
		Short: "Preview compiled stages, resolved images, and assertions for a suite",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			compiled, err := suite.Load(suiteRef, suite.LoadOptions{
				Registry:    registry,
				Runtimes:    runtimes,
				Enable:      enable,
				GPUs:        gpus,
				GPUsSet:     cmd.Flags().Changed("gpus"),
				StageFilter: stages,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "Suite:  %s (%s)\nSource: %s\n\n", compiled.Name, compiled.DisplayName, compiled.Source); err != nil {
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
	cmd.Flags().StringVar(&registry, "registry", "", "Rewrite image registry prefix")
	cmd.Flags().StringArrayVar(&runtimes, "runtime", nil, "Override runtime image (name=image)")
	cmd.Flags().StringArrayVar(&enable, "enable", nil, "Enable optional suite requirements")
	cmd.Flags().StringArrayVar(&stages, "stage", nil, "Filter to specific stage name(s)")
	cmd.Flags().IntVar(&gpus, "gpus", 0, "Override GPU count")

	return cmd
}

func newStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status <output-dir>",
		Short: "Display the scorecard for an active or completed certification run",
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

func buildSuiteChoices() ([]tui.SuiteChoice, error) {
	names, err := suites.List()
	if err != nil {
		return nil, err
	}

	choices := make([]tui.SuiteChoice, 0, len(names))

	for _, name := range names {
		compiled, cErr := suite.Load(name, suite.LoadOptions{})
		if cErr != nil {
			continue
		}

		stageNames := make([]string, len(compiled.Stages))
		for i, st := range compiled.Stages {
			stageNames[i] = st.Name
		}

		choices = append(choices, tui.SuiteChoice{
			Name:        name,
			DisplayName: compiled.DisplayName,
			Stages:      stageNames,
		})
	}

	return choices, nil
}

func hostName(inv *host.Inventory) string {
	if inv == nil {
		return ""
	}

	return inv.Hostname
}
