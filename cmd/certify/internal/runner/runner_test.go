// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Azure/unbounded/cmd/certify/internal/engine"
	"github.com/Azure/unbounded/cmd/certify/internal/host"
	"github.com/Azure/unbounded/cmd/certify/internal/suite"
)

type fakeEngine struct {
	cached map[string]bool
	pulled []string
	onRun  func(spec engine.RunSpec, out io.Writer) (int, error)
}

func (f *fakeEngine) Name() string { return "fake" }

func (f *fakeEngine) HasImage(_ context.Context, image string) (bool, error) {
	return f.cached[image], nil
}

func (f *fakeEngine) PullImage(_ context.Context, image string, out io.Writer) error {
	f.pulled = append(f.pulled, image)
	_, _ = io.WriteString(out, "pulled "+image+"\n")

	return nil
}

func (f *fakeEngine) RunContainer(_ context.Context, spec engine.RunSpec, out io.Writer) (int, error) {
	return f.onRun(spec, out)
}

func TestRunnerEndToEndAndSummaryPersistence(t *testing.T) {
	t.Parallel()

	compiled, err := suite.Load("gpu-recurring", suite.LoadOptions{})
	if err != nil {
		t.Fatalf("suite.Load() error = %v", err)
	}

	eng := &fakeEngine{
		cached: map[string]bool{},
		onRun: func(spec engine.RunSpec, out io.Writer) (int, error) {
			var resDir string

			for _, m := range spec.Mounts {
				if m.Target == "/results" {
					resDir = m.Source
				}
			}

			_, _ = io.WriteString(out, "running "+spec.Env["CERTIFICATION_STAGE_NAME"]+"\n")
			_ = os.WriteFile(filepath.Join(resDir, "verdict"), []byte("Pass"), 0o644)
			_ = os.WriteFile(filepath.Join(resDir, "reason"), []byte("Verified"), 0o644)
			_ = os.WriteFile(filepath.Join(resDir, "measurements.json"),
				[]byte(`{"scriptResult":"Pass","eccUncorrectableCount":0,"observedGPUCount":3,"peakBusBandwidthGBps":612.5}`), 0o644)

			return 0, nil
		},
	}

	outDir := filepath.Join(t.TempDir(), "run-out")
	inv := &host.Inventory{
		Hostname: "gb200-canary",
		GPUs: []host.GPU{
			{Index: 0, UUID: "GPU-0", Name: "NVIDIA GB200"},
			{Index: 1, UUID: "GPU-1", Name: "NVIDIA GB200"},
			{Index: 2, UUID: "GPU-2", Name: "NVIDIA GB200"},
		},
	}

	summary, err := Run(context.Background(), Options{
		Suite:      compiled,
		Engine:     eng,
		Inventory:  inv,
		GPUDevices: "0,2",
		OutputDir:  outDir,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if summary.Status != "Passed" {
		t.Fatalf("summary.Status = %q, want Passed", summary.Status)
	}

	if len(eng.pulled) != 1 {
		t.Fatalf("expected 1 unique image pull across 2 stages, got %d", len(eng.pulled))
	}

	reloaded, err := LoadSummary(outDir)
	if err != nil {
		t.Fatalf("LoadSummary() error = %v", err)
	}

	if len(reloaded.Stages) != 2 || reloaded.Stages[0].State != StatePassed || reloaded.Stages[1].State != StatePassed {
		t.Fatalf("unexpected reloaded stages: %+v", reloaded.Stages)
	}
}
