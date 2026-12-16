# `certify` - Single-Node GPU Pre-Certification TUI CLI

`certify` is a standalone, single-binary TUI CLI for **single-node GPU
pre-certification**. Operators run it directly on a local or SSH-attached GPU
machine to qualify hardware before admitting the node to a cluster, without
requiring Kubernetes, CRDs, or Argo Workflows.

*(Multi-node cross-host fabric qualification such as `gpu-fabric.yaml` requires
cluster-level rendezvous orchestration; `certify` focuses strictly on
single-node GPU pre-certification.)*

All declarative certification suites and 26 verification scripts under
`deploy/certification/suites/` are embedded via `go:embed`.

## Build

```bash
make certify-build
# Cross-compile static binary for Grace Blackwell ARM64 (GB200/GB300) or x86_64 (B200/H100/H200):
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o bin/certify ./cmd/certify
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o bin/certify ./cmd/certify
```

## Quick Start

### 1. Interactive TUI (Local or Over SSH)

```bash
scp bin/certify user@gpu-node:~/certify
ssh -t user@gpu-node ./certify
```

- **Pre-cert launcher:** Pick the single-node suite (`gpu-recurring`,
  `gpu-burnin`, or `gpu-extended`), cycle **GPU Type** (`t`: `gb200`, `gb300`,
  `b200`, `h200`, `h100`, etc.), **GPU Count** (`g`: `4`, `8`, `2`, `1`), and
  **Target Devices** (`d`: `all` or detected idle subset), while viewing the
  exact equivalent CLI command before launching.
- **Live dashboard:** Clearly labeled **Single-Node Pre-Cert** header, progress
  bar, human-readable durations (`30m05s`), plain-English stage descriptions,
  formatted metrics with units (`76.6 GB/s`, `0 ECC`), assertions (`✓`/`✗`),
  auto-focus on the first failed stage on completion, plus `s`/`Tab` for a
  single-screen **Scorecard Overview** and `l` for **Full Raw Logs**.

### 2. Direct Commands by GPU Type & GPU Count

```bash
# List supported GPU hardware profiles and default per-node GPU counts
certify profiles

# Pre-certify a 4-GPU NVIDIA GB200 Grace Blackwell node (full burn-in)
certify run --suite gpu-burnin --gpu-type gb200 --gpus 4

# Quick single-node health check on a 4-GPU GB200 node
certify run --suite gpu-recurring --gpu-type gb200 --gpus 4

# Pre-certify an 8-GPU NVIDIA B200 or H100 node
certify run --suite gpu-burnin --gpu-type b200 --gpus 8
certify run --suite gpu-recurring --gpu-type h100 --gpus 8

# Pull images from a private registry mirror or override a runtime image
certify run --suite gpu-burnin --gpu-type gb200 --gpus 4 --registry myacr.azurecr.io/mirror
certify run --suite gpu-burnin --gpu-type gb200 --gpus 4 --runtime pytorch=myacr.azurecr.io/pytorch@sha256:...

# Non-interactive / CI / detached SSH burn-in + status check
certify run --suite gpu-burnin --gpu-type gb200 --gpus 4 --no-tui --output-dir ./cert-run
certify status ./cert-run
```

## Supported Single-Node GPU Profiles (`certify profiles`)

| `--gpu-type` | Default `--gpus` | Host Arch | Interconnect |
| --- | --- | --- | --- |
| `gb300` | `4` | `arm64` | NVLink / NVSwitch |
| `gb200` | `4` | `arm64` | NVLink / NVSwitch |
| `b300` | `8` | `amd64` | NVLink / NVSwitch |
| `b200` | `8` | `amd64` | NVLink / NVSwitch |
| `h200` | `8` | `amd64` | NVLink / NVSwitch |
| `h100` | `8` | `amd64` | NVLink / NVSwitch |
| `a100` | `8` | `amd64` | NVLink / NVSwitch |
| `l40s` | `8` | `amd64` | PCIe |
| `l40` | `8` | `amd64` | PCIe |
| `rtxpro6000` | `8` | `amd64` | PCIe |

## Container Runtime Auto-Detection

`certify` auto-detects the first available container runtime in order (or select
explicitly with `--engine`):

1. `docker` (`--gpus all` / `--gpus device=...`)
2. `podman` (CDI `--device nvidia.com/gpu=...`)
3. `nerdctl` (`--gpus ...`)
4. `ctr` (bare `containerd` with `/usr/bin/nvidia-container-runtime`, useful on
   stock Unbounded/Kubernetes nodes with no Docker or Podman installed)

Local image caches are checked by exact digest before pulling.

## Active-GPU Safety Guard

Before starting GPU stages, `certify` inspects `nvidia-smi` (searching `PATH`,
`/run/host-nvidia-bin/nvidia-smi`, and `/run/nvidia/driver/usr/bin/nvidia-smi`)
for active compute processes on the selected GPUs. If any selected GPU is busy,
`certify` aborts and prints the conflicting PIDs plus an idle `--gpu-devices`
suggestion unless `--force` is passed.
