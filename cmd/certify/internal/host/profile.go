// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"fmt"
	"strings"
)

// GPUProfile describes a supported single-node GPU hardware configuration
// (GPU SKU, default per-node GPU count, CPU architecture, and product match
// pattern for gpu-inventory / hardware-preflight validation).
type GPUProfile struct {
	Type         string `json:"type"`
	DisplayName  string `json:"displayName"`
	DefaultGPUs  int    `json:"defaultGPUs"`
	HostArch     string `json:"hostArch"`
	ProductToken string `json:"productToken"`
	ProductRegex string `json:"productRegex"`
	Interconnect string `json:"interconnect"`
}

// Profiles lists supported single-node GPU hardware profiles in display order.
var Profiles = []GPUProfile{
	{Type: "gb300", DisplayName: "NVIDIA GB300 (Grace Blackwell)", DefaultGPUs: 4, HostArch: "arm64", ProductToken: "GB300", ProductRegex: ".*GB300.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "gb200", DisplayName: "NVIDIA GB200 (Grace Blackwell)", DefaultGPUs: 4, HostArch: "arm64", ProductToken: "GB200", ProductRegex: ".*GB200.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "b300", DisplayName: "NVIDIA B300 (Blackwell)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "B300", ProductRegex: ".*B300.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "b200", DisplayName: "NVIDIA B200 (Blackwell)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "B200", ProductRegex: ".*B200.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "h200", DisplayName: "NVIDIA H200 (Hopper)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "H200", ProductRegex: ".*H200.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "h100", DisplayName: "NVIDIA H100 (Hopper)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "H100", ProductRegex: ".*H100.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "a100", DisplayName: "NVIDIA A100 (Ampere)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "A100", ProductRegex: ".*A100.*", Interconnect: "NVLink / NVSwitch"},
	{Type: "l40s", DisplayName: "NVIDIA L40S (Ada)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "L40S", ProductRegex: ".*L40S.*", Interconnect: "PCIe"},
	{Type: "l40", DisplayName: "NVIDIA L40 (Ada)", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "L40", ProductRegex: ".*L40.*", Interconnect: "PCIe"},
	{Type: "rtxpro6000", DisplayName: "NVIDIA RTX PRO 6000", DefaultGPUs: 8, HostArch: "amd64", ProductToken: "RTX PRO 6000", ProductRegex: ".*RTX PRO 6000.*", Interconnect: "PCIe"},
}

// SupportedGPUTypes returns the canonical list of --gpu-type values.
func SupportedGPUTypes() []string {
	out := make([]string, len(Profiles))
	for i, p := range Profiles {
		out[i] = p.Type
	}

	return out
}

// LookupProfile resolves a --gpu-type value (case-insensitive).
func LookupProfile(gpuType string) (GPUProfile, error) {
	norm := strings.ToLower(strings.TrimSpace(gpuType))
	for _, p := range Profiles {
		if p.Type == norm {
			return p, nil
		}
	}

	return GPUProfile{}, fmt.Errorf("unknown --gpu-type %q (supported: auto, %s)", gpuType, strings.Join(SupportedGPUTypes(), ", "))
}

// DetectProfile infers the GPUProfile from detected host GPU product names.
func (inv *Inventory) DetectProfile() (GPUProfile, bool) {
	if inv == nil || len(inv.GPUs) == 0 {
		return GPUProfile{}, false
	}

	upper := strings.ToUpper(inv.GPUs[0].Name)
	for _, p := range Profiles {
		if strings.Contains(upper, strings.ToUpper(p.ProductToken)) {
			return p, true
		}
	}

	return GPUProfile{}, false
}
