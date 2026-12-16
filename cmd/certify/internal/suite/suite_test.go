// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package suite

import (
	"strings"
	"testing"
)

func TestLoadAllEmbeddedSuites(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		enable     []string
		wantStages int
	}{
		{name: "gpu-recurring", wantStages: 2},
		{name: "gpu-burnin", wantStages: 7},
		{name: "gpu-burnin", enable: []string{"certification-storage"}, wantStages: 8},
		{name: "gpu-fabric", wantStages: 2},
		{name: "gpu-extended", wantStages: 20},
		{name: "gpu-extended", enable: []string{"certification-storage"}, wantStages: 25},
	}

	for _, tc := range cases {
		compiled, err := Load(tc.name, LoadOptions{Enable: tc.enable})
		if err != nil {
			t.Fatalf("Load(%q, enable=%v) error = %v", tc.name, tc.enable, err)
		}

		if len(compiled.Stages) != tc.wantStages {
			t.Fatalf("Load(%q, enable=%v) stages = %d, want %d", tc.name, tc.enable, len(compiled.Stages), tc.wantStages)
		}
	}
}

func TestRegistryAndRuntimeOverrides(t *testing.T) {
	t.Parallel()

	compiled, err := Load("gpu-burnin", LoadOptions{
		Registry:    "myacr.azurecr.io/mirror",
		Runtimes:    []string{"dcgm=custom.io/dcgm@sha256:1111"},
		StageFilter: []string{"gpu-inventory,dcgm-level4"},
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if len(compiled.Stages) != 2 {
		t.Fatalf("expected 2 filtered stages, got %d", len(compiled.Stages))
	}

	if !strings.HasPrefix(compiled.Stages[0].Image, "myacr.azurecr.io/mirror/nvidia/pytorch@sha256:") {
		t.Fatalf("unexpected rewritten pytorch image: %s", compiled.Stages[0].Image)
	}

	if compiled.Stages[1].Image != "custom.io/dcgm@sha256:1111" {
		t.Fatalf("unexpected overridden dcgm image: %s", compiled.Stages[1].Image)
	}
}

func TestGPUTypeProfileAndSingleNodeScope(t *testing.T) {
	t.Parallel()

	gb200, err := Load("gpu-burnin", LoadOptions{
		GPUType:      "gb200",
		ProductRegex: "GB200",
		GPUs:         4,
		GPUsSet:      true,
	})
	if err != nil {
		t.Fatalf("Load(gpu-burnin, gb200/4) error = %v", err)
	}

	if !gb200.IsSingleNode() || gb200.ExpectedGPUs != 4 || gb200.GPUType != "gb200" {
		t.Fatalf("unexpected gb200 compiled metadata: %+v", gb200)
	}

	if gb200.Stages[0].GPUs != 4 || gb200.Stages[0].Env["EXPECTED_GPU_PRODUCT_REGEX"] != "GB200" {
		t.Fatalf("expected stage 0 to pin 4 GB200 GPUs, got gpus=%d env=%v", gb200.Stages[0].GPUs, gb200.Stages[0].Env)
	}

	fabric, err := Load("gpu-fabric", LoadOptions{})
	if err != nil {
		t.Fatalf("Load(gpu-fabric) error = %v", err)
	}

	if fabric.IsSingleNode() {
		t.Fatalf("expected gpu-fabric to be marked multi-node (participants=%d)", fabric.Participants)
	}
}

func TestEvaluateAssertions(t *testing.T) {
	t.Parallel()

	meas, err := ParseMeasurements([]byte(`{"scriptResult":"Pass","eccUncorrectableCount":0,"peakBusBandwidthGBps":655.4,"healthy":true}`))
	if err != nil {
		t.Fatalf("ParseMeasurements() error = %v", err)
	}

	results := EvaluateAssertions([]AssertionConfig{
		{Name: "pass", Metric: "scriptResult", Operator: "StatusEquals", Expected: "Pass"},
		{Name: "ecc", Metric: "eccUncorrectableCount", Operator: "Maximum", Expected: 0},
		{Name: "bw", Metric: "peakBusBandwidthGBps", Operator: "Minimum", Expected: 500},
		{Name: "range", Metric: "peakBusBandwidthGBps", Operator: "Range", Minimum: 600, Maximum: 700},
		{Name: "bool", Metric: "healthy", Operator: "BooleanEquals", Expected: true},
		{Name: "fail-min", Metric: "peakBusBandwidthGBps", Operator: "Minimum", Expected: 900},
	}, meas)

	for i := range 5 {
		if !results[i].Passed {
			t.Fatalf("assertion %q unexpectedly failed: %s", results[i].Name, results[i].Message)
		}
	}

	if results[5].Passed {
		t.Fatalf("expected assertion %q to fail", results[5].Name)
	}
}
