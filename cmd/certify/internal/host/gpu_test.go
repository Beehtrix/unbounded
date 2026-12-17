// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package host

import "testing"

func TestParseAndActiveWorkloadGuard(t *testing.T) {
	t.Parallel()

	gpuCSV := `0, GPU-aaa, NVIDIA GB200, 580.82.07, 0, 189471
1, GPU-bbb, NVIDIA GB200, 580.82.07, 170081, 189471
2, GPU-ccc, NVIDIA GB200, 580.82.07, 0, 189471
3, GPU-ddd, NVIDIA GB200, 580.82.07, 0, 189471`

	appCSV := `GPU-bbb, 1805232, VLLM::EngineCore, 170068`

	gpus := ParseGPUCSV(gpuCSV)
	if len(gpus) != 4 {
		t.Fatalf("expected 4 GPUs, got %d", len(gpus))
	}

	apps := ParseComputeAppsCSV(appCSV, gpus)
	if len(apps) != 1 || apps[0].GPUIndex != 1 {
		t.Fatalf("unexpected parsed apps: %+v", apps)
	}

	inv := &Inventory{Hostname: "gb200-test", GPUs: gpus, Apps: apps}

	if got := inv.IdleDeviceSpec(); got != "0,2,3" {
		t.Fatalf("IdleDeviceSpec() = %q, want 0,2,3", got)
	}

	busyAll, err := inv.BusyAppsForSelection("all")
	if err != nil || len(busyAll) != 1 {
		t.Fatalf("BusyAppsForSelection(all) = (%v, %v), want 1 busy app", busyAll, err)
	}

	busyIdle, err := inv.BusyAppsForSelection("0,2,3")
	if err != nil || len(busyIdle) != 0 {
		t.Fatalf("BusyAppsForSelection(0,2,3) = (%v, %v), want 0 busy apps", busyIdle, err)
	}

	if _, err := inv.SelectedGPUs("9"); err == nil {
		t.Fatalf("expected error for unknown GPU index 9")
	}

	prof, ok := inv.DetectProfile()
	if !ok || prof.Type != "gb200" || prof.DefaultGPUs != 4 {
		t.Fatalf("DetectProfile() = (%+v, %v), want gb200 (4 GPUs)", prof, ok)
	}

	b200, err := LookupProfile("B200")
	if err != nil || b200.DefaultGPUs != 8 || b200.ProductRegex != ".*B200.*" {
		t.Fatalf("LookupProfile(B200) = (%+v, %v), want 8 GPUs / .*B200.*", b200, err)
	}

	if _, err := LookupProfile("unknown-sku"); err == nil {
		t.Fatalf("expected error for unknown GPU profile")
	}
}
