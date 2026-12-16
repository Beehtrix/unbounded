#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

exec python3 - "$@" <<'PY'
import json, os, pathlib, shutil, signal, subprocess, tempfile, time

results_dir = pathlib.Path(os.environ.get("CERTIFICATION_RESULTS_DIR") or "/results")
(results_dir / "artifacts").mkdir(parents=True, exist_ok=True)
dcgm_host = os.environ.get("DCGM_HOST") or "127.0.0.1:5555"
power_dur = os.environ.get("DCGM_TARGETED_POWER_DURATION") or "1200s"
stress_dur = os.environ.get("DCGM_TARGETED_STRESS_DURATION") or "1200s"

def finish(verdict, reason, meas, code):
    meas["scriptResult"] = verdict
    for name, text in (("verdict", verdict), ("reason", reason),
                       ("measurements.json", json.dumps(meas, sort_keys=True, separators=(",", ":"), allow_nan=False))):
        (results_dir / name).write_text(text, encoding="utf-8")
    raise SystemExit(code)

def base_meas(observed=0, visible=None, **extra):
    return {"coveredDevices": [], "coveredGPUCount": 0, "observedGPUCount": observed,
            "testCount": 0, "visibleDevices": [] if visible is None else visible, **extra}

def inconclusive(reason, message):
    finish("Inconclusive", reason, base_meas(diagnosticSuite="4", error=message), 2)

expected_raw = (os.environ.get("EXPECTED_GPU_COUNT") or "0").strip()
if not expected_raw.isdigit():
    inconclusive("InvalidConfiguration", "EXPECTED_GPU_COUNT must be a nonnegative integer")
expected = int(expected_raw)

if expected == 0 and shutil.which("nvidia-smi"):
    try:
        q = subprocess.run(["nvidia-smi", "--query-gpu=index", "--format=csv,noheader,nounits"],
                           capture_output=True, text=True, timeout=30, check=False)
        if q.returncode == 0:
            expected = sum(1 for line in q.stdout.splitlines() if line.strip().isdigit())
    except (subprocess.TimeoutExpired, OSError):
        pass
if expected < 1:
    inconclusive("NVIDIAInventoryUnavailable", "unable to determine positive GPU count")
if not shutil.which("dcgmi"):
    inconclusive("DCGMIUnavailable", "dcgmi is unavailable")

tmp_dir = pathlib.Path(tempfile.mkdtemp())
pid_file = tmp_dir / "nv-hostengine.pid"
active_proc = None

def kill_hostengine():
    try:
        os.kill(int(pid_file.read_text(encoding="utf-8").strip()), signal.SIGTERM)
    except (OSError, ValueError):
        pass
    pid_file.unlink(missing_ok=True)

def handle_signal(sig, _frame):
    if active_proc is not None and active_proc.poll() is None:
        try:
            active_proc.terminate()
            active_proc.wait(timeout=10)
        except (subprocess.TimeoutExpired, OSError):
            try:
                active_proc.kill()
                active_proc.wait(timeout=5)
            except (subprocess.TimeoutExpired, OSError):
                pass
    raise SystemExit(128 + sig)

for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
    signal.signal(sig, handle_signal)

def probe(host, timeout_s):
    try:
        return subprocess.run(["dcgmi", "discovery", "--host", host, "-l"],
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                              timeout=timeout_s, check=False).returncode == 0
    except (subprocess.TimeoutExpired, OSError):
        return False

try:
    ready = False
    for cand in dict.fromkeys((dcgm_host, "127.0.0.1:5555")):
        if probe(cand, 5):
            dcgm_host, ready = cand, True
            break
    if not ready and shutil.which("nv-hostengine"):
        for port in (5555, 5556, 5557):
            kill_hostengine()
            cmd = ["nv-hostengine", "-p", str(port), "-f", str(tmp_dir / "nv-hostengine.log"), "--pid", str(pid_file)]
            if subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False).returncode != 0:
                continue
            if any(probe(f"127.0.0.1:{port}", 3) or time.sleep(1) for _ in range(10)):
                dcgm_host, ready = f"127.0.0.1:{port}", True
                break
            kill_hostengine()
    if not ready:
        inconclusive("DCGMHostUnavailable", "unable to reach DCGM hostengine")
    active_proc = subprocess.Popen([
        "dcgmi", "diag", "--host", dcgm_host, "--run", "4", "--json", "--verbose",
        "-p", f"targeted_power.test_duration={power_dur}",
        "-p", f"targeted_stress.test_duration={stress_dur}",
        "-p", "nvbandwidth.is_allowed=true",
    ], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    try:
        proc_stdout, proc_stderr = active_proc.communicate()
        proc_rc = active_proc.returncode
    finally:
        active_proc = None
finally:
    kill_hostengine()
    shutil.rmtree(tmp_dir, ignore_errors=True)

visible = [f"gpu-index-{i}" for i in range(expected)]
raw_text = proc_stdout.strip()
if not raw_text:
    finish("Inconclusive", "DCGMOutputEmpty",
           base_meas(expected, visible, dcgmiExitCode=proc_rc, stderr=proc_stderr.strip()[:512]), 2)
try:
    payload = json.loads(raw_text)
except json.JSONDecodeError as err:
    finish("Inconclusive", "DCGMOutputInvalidJSON", base_meas(expected, visible, error=str(err)), 2)
if not isinstance(payload, dict):
    finish("Inconclusive", "DCGMOutputInvalidJSON", base_meas(expected, visible, error="expected JSON object"), 2)

root = payload.get("DCGM Diagnostic") or payload.get("DCGM GPU Diagnostic") or payload
categories = root.get("test_categories", []) if isinstance(root, dict) else []
covered, failed_tests, test_count = set(), set(), 0

def add_gpu_id(val, allow_str=True):
    if isinstance(val, int) and not isinstance(val, bool):
        covered.add(val)
    elif allow_str and isinstance(val, str) and val.strip().isdigit():
        covered.add(int(val.strip()))

for group in payload.get("entity_groups") or []:
    if isinstance(group, dict) and group.get("entity_group") == "GPU":
        for ent in group.get("entities") or []:
            if isinstance(ent, dict):
                add_gpu_id(ent.get("entity_id"), allow_str=False)

for cat in categories:
    for test in (cat.get("tests") or []) if isinstance(cat, dict) else []:
        if not isinstance(test, dict):
            continue
        name = str(test.get("name", "unknown"))
        test_count += 1
        summary = test.get("test_summary")
        if isinstance(summary, dict) and str(summary.get("status", "")).strip().lower() == "fail":
            failed_tests.add(name)
        for entry in test.get("results") or []:
            if not isinstance(entry, dict):
                continue
            if entry.get("entity_group") == "GPU":
                add_gpu_id(entry.get("entity_id"))
            gids = entry.get("gpu_ids", [])
            for gid in (gids.split(",") if isinstance(gids, str) else (gids if isinstance(gids, list) else [])):
                add_gpu_id(str(gid))
            if str(entry.get("status", "")).strip().lower() == "fail":
                failed_tests.add(name)

covered_devices = [f"gpu-index-{i}" for i in sorted(covered) if 0 <= i < expected]
measurements = {
    "coveredDevices": covered_devices, "coveredGPUCount": len(covered_devices), "dcgmiExitCode": proc_rc,
    "diagnosticSuite": "4", "failedTestCount": len(failed_tests), "observedGPUCount": expected,
    "testCount": test_count, "visibleDevices": visible,
}
if test_count == 0:
    finish("Inconclusive", "DCGMNoTestsReported", measurements, 2)
if failed_tests or proc_rc != 0:
    finish("Fail", "DCGMLevel4Failed", measurements, 1)
if len(covered_devices) < expected:
    finish("Fail", "DCGMIncompleteGPUCoverage", measurements, 1)
finish("Pass", "DCGMLevel4Passed", measurements, 0)
PY
