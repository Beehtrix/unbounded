# `certify` - Local GPU Pre-Certification TUI CLI

`certify` is a standalone, single-binary TUI CLI for running Unbounded GPU
pre-certification suites directly on a local or SSH-attached GPU machine without
requiring Kubernetes, CRDs, or Argo Workflows.

All 4 declarative certification suites and 26 verification scripts under
`deploy/certification/suites/` are embedded via `go:embed`.

## Build

```bash
make certify-build
# Cross-compile static binary for Linux ARM64 (e.g. Grace Blackwell GB200) or AMD64:
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o bin/certify ./cmd/certify
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o bin/certify ./cmd/certify
```

## Usage

### Interactive TUI (Local or Over SSH)

```bash
scp bin/certify user@gpu-node:~/certify
ssh -t user@gpu-node ./certify
```

- **Suite picker:** Navigate embedded suites (`↑`/`↓` or `j`/`k`) with live host
  GPU inventory (`idle` vs `busy`) and stage preview; press `Enter` to launch.
- **Live dashboard:** Split-pane progress bar, per-stage status badges &
  spinners, live measurements, typed assertion scorecard (`✓`/`✗`), and
  streaming logs/artifacts. After completion, browse stages with `↑`/`↓` before
  pressing `Enter` or `q` to print the scrollback summary.

### Direct, Mirror, and Detached Runs

```bash
# List embedded suites or preview resolved images & stages
certify list
certify inspect --suite gpu-burnin

# Run a quick recurring health check on specific idle GPUs
certify run --suite gpu-recurring --gpu-devices 0,2,3

# Pull images from a private registry mirror or override a runtime image
certify run --suite gpu-burnin --registry myacr.azurecr.io/mirror
certify run --suite gpu-burnin --runtime pytorch=myacr.azurecr.io/pytorch@sha256:...

# Non-interactive / CI / detached SSH burn-in
certify run --suite gpu-burnin --no-tui --output-dir ./cert-run

# Inspect an active or completed run's scorecard from summary.json
certify status ./cert-run
```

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
