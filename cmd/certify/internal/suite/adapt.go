// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package suite

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
)

// isSingleGPUStage reports whether a stage intentionally tests exactly 1 GPU
// (e.g. r16-gpu-one-device) regardless of the node's total GPU count.
func isSingleGPUStage(st StageConfig) bool {
	if st.GPUs != nil && *st.GPUs == 1 {
		return true
	}

	one := big.NewRat(1, 1)

	for _, a := range st.Assertions {
		if a.Metric == "visibleGpuCount" && a.Operator == "Range" {
			if minRat, err1 := toRat(a.Minimum); err1 == nil {
				if maxRat, err2 := toRat(a.Maximum); err2 == nil {
					if minRat.Cmp(one) == 0 && maxRat.Cmp(one) == 0 {
						return true
					}
				}
			}
		}
	}

	return false
}

// adaptStageForHardware rewrites suite-default hardware assumptions (such as
// 8x B200 defaults in gpu-extended.yaml) to match the operator's selected
// --gpu-type and --gpus configuration (for example, --gpu-type gb200 --gpus 4).
func adaptStageForHardware(
	st StageConfig,
	gpus int,
	env map[string]string,
	assertions []AssertionConfig,
	opts LoadOptions,
) (int, []AssertionConfig) {
	singleGPU := isSingleGPUStage(st)
	if singleGPU {
		gpus = 1
	}

	// 1. Overwrite GPU product regex when --gpu-type is resolved.
	if opts.ProductRegex != "" {
		if _, exists := env["EXPECTED_GPU_PRODUCT_REGEX"]; exists || st.Script == "scripts/gpu-inventory.sh" {
			env["EXPECTED_GPU_PRODUCT_REGEX"] = opts.ProductRegex
		}
	}

	// 2. Rewrite GPU count, contiguous device list, and JSON indices when --gpus is set.
	if opts.GPUsSet && gpus > 0 && !singleGPU {
		countStr := strconv.Itoa(gpus)

		for _, key := range []string{
			"EXPECTED_GPU_COUNT",
			"CERTIFICATION_EXPECTED_GPU_COUNT",
			"OBSERVED_GPU_ALLOCATABLE",
			"OBSERVED_GPU_CAPACITY",
		} {
			if _, exists := env[key]; exists {
				env[key] = countStr
			}
		}

		if _, exists := env["GPU_DEVICES"]; exists {
			env["GPU_DEVICES"] = contiguousDeviceList(gpus)
		}

		if _, exists := env["EXPECTED_GPU_INDICES_JSON"]; exists {
			env["EXPECTED_GPU_INDICES_JSON"] = contiguousIndicesJSON(gpus)
		}

		if rawLinks, exists := env["HEALTH_LINKS_JSON"]; exists {
			if pruned, ok := pruneHealthLinksJSON(rawLinks, gpus); ok {
				env["HEALTH_LINKS_JSON"] = pruned
			}
		}
	}

	// 3. Adapt host hardware preflight & CPU STREAM expectations for non-B200 SKUs
	// (e.g. 4x NVIDIA GB200 / GB300 Grace ARM64 nodes with 144 CPUs).
	isGrace := opts.GPUType == "gb200" || opts.GPUType == "gb300"
	if rawHW, exists := env["EXPECTED_HARDWARE_JSON"]; exists && (opts.GPUType != "" && opts.GPUType != "b200" || (opts.GPUsSet && gpus != 8)) {
		if adapted, ok := adaptExpectedHardwareJSON(rawHW, opts.GPUType, opts.ProductRegex, gpus, isGrace); ok {
			env["EXPECTED_HARDWARE_JSON"] = adapted
		}
	}

	if isGrace {
		if _, exists := env["EXPECTED_CPU_MODEL_REGEX"]; exists {
			env["EXPECTED_CPU_MODEL_REGEX"] = ".*"
		}

		if _, exists := env["EXPECTED_ONLINE_CPU_COUNT"]; exists {
			env["EXPECTED_ONLINE_CPU_COUNT"] = "144"
		}

		if _, exists := env["EXPECTED_NUMA_NODE_COUNT"]; exists {
			env["EXPECTED_NUMA_NODE_COUNT"] = "34"
		}
	}

	// 4. Scale GPU-count range assertions (e.g. hbmGpuCount, observedGPUCount,
	// coveredGPUCount) without touching non-GPU counts such as completeMetricFamilies.
	if opts.GPUsSet && gpus > 0 && !singleGPU && len(assertions) > 0 {
		out := make([]AssertionConfig, len(assertions))
		copy(out, assertions)

		for i := range out {
			switch out[i].Metric {
			case "hbmGpuCount", "observedGPUCount", "coveredGPUCount":
				switch out[i].Operator {
				case "Range":
					out[i].Minimum = gpus
					out[i].Maximum = gpus
				case "Equals", "Minimum":
					out[i].Expected = gpus
				}
			}
		}

		assertions = out
	}

	return gpus, assertions
}

func contiguousDeviceList(n int) string {
	parts := make([]string, n)
	for i := range n {
		parts[i] = strconv.Itoa(i)
	}

	return strings.Join(parts, ",")
}

func contiguousIndicesJSON(n int) string {
	return "[" + contiguousDeviceList(n) + "]"
}

func pruneHealthLinksJSON(raw string, gpus int) (string, bool) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return "", false
	}

	kept := make(map[string]any, gpus)
	for i := range gpus {
		key := strconv.Itoa(i)
		if v, ok := parsed[key]; ok {
			kept[key] = v
		}
	}

	out, err := json.Marshal(kept)
	if err != nil {
		return "", false
	}

	return string(out), true
}

func adaptExpectedHardwareJSON(raw, gpuType, productRegex string, gpus int, isGrace bool) (string, bool) {
	var hw map[string]any
	if err := json.Unmarshal([]byte(raw), &hw); err != nil {
		return "", false
	}

	if gpuObj, ok := hw["gpu"].(map[string]any); ok {
		if gpus > 0 {
			gpuObj["count"] = gpus
		}

		if productRegex != "" {
			gpuObj["product_regex"] = productRegex
		}

		if gpuType != "" && gpuType != "b200" {
			gpuObj["vbios_regex"] = ".*"
		}
	}

	if gpuType != "" && gpuType != "b200" {
		if cpuObj, ok := hw["cpu"].(map[string]any); ok {
			cpuObj["model_regex"] = ".*"
			if isGrace {
				cpuObj["online_count"] = 144
				cpuObj["numa_nodes"] = 34
			}
		}

		if isGrace {
			hw["memory_min_mib"] = 500000
		}

		// Drop B200-node-specific NIC, InfiniBand, and Samsung NVMe serial/model lists
		// when running on a different hardware SKU profile.
		hw["nics"] = []any{}
		hw["fabric"] = []any{}
		hw["nvme"] = []any{}
	}

	out, err := json.Marshal(hw)
	if err != nil {
		return "", false
	}

	return string(out), true
}
