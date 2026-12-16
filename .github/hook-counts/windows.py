"""Run a paired block of the unmodified hook latency benchmark on Windows."""

import argparse
from contextlib import contextmanager
import ctypes
import hashlib
import json
import multiprocessing as mp
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time

from provenance import checkouts
from run import digest, require


ROOT = Path(__file__).resolve().parents[3]
OUT = ROOT / "receipts"
PRODUCTS = {"C": ROOT / "control", "P": ROOT / "provider"}
METRICS = ("internal_median", "internal_p99", "wall_median", "wall_p99")


def write(name, value):
    (OUT / name).write_text(json.dumps(value, indent=2) + "\n", encoding="utf-8")


def process_barrier():
    # A new console or a detached process still inherits the Windows job.
    # Include this driver so even a very short-lived parent cannot race assignment.
    class Accounting(ctypes.Structure):
        _fields_ = [("times", ctypes.c_int64 * 4), ("faults", ctypes.c_uint32),
                    ("total", ctypes.c_uint32), ("active", ctypes.c_uint32),
                    ("terminated", ctypes.c_uint32)]

    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.CreateJobObjectW.restype = ctypes.c_void_p
    job = ctypes.c_void_p(kernel.CreateJobObjectW(None, None))
    if not job or not kernel.AssignProcessToJobObject(job, ctypes.c_void_p(-1)):
        raise ctypes.WinError(ctypes.get_last_error())

    def wait():
        info = Accounting()
        while True:
            if not kernel.QueryInformationJobObject(job, 1, ctypes.byref(info), ctypes.sizeof(info), None):
                raise ctypes.WinError(ctypes.get_last_error())
            if info.active == 1:
                return {"total_processes": info.total, "live_descendants": 0}
            time.sleep(0.1)

    return wait


def cpu_worker(ready, stop, receipt):
    block = bytes(1024 * 1024)
    batches = 0
    start, cpu = time.time_ns(), time.process_time_ns()
    ready.set()
    while not stop.is_set():
        hashlib.sha256(block).digest()
        batches += 1
    write(receipt, {"pid": os.getpid(), "sha256_mib": batches, "start_ns": start,
                    "end_ns": time.time_ns(), "cpu_ns": time.process_time_ns() - cpu})
    require(batches > 0, "empty background workload")


@contextmanager
def background(prefix, count):
    stop = mp.Event()
    workers = []
    try:
        for i in range(count):
            ready = mp.Event()
            worker = mp.Process(target=cpu_worker, args=(ready, stop, f"{prefix}-cpu-{i}.json"))
            worker.start()
            workers.append(worker)
            while not ready.wait(0.1):
                require(worker.is_alive(), "background worker did not start")
        yield
        require(all(p.is_alive() for p in workers), "background workload interrupted")
    finally:
        stop.set()
        for p in workers:
            p.join()
        require(all(p.exitcode == 0 for p in workers), "background worker failed")


def prepare(root, bench, temp):
    # Both modules resolve inside this checkout. Drop any inherited service,
    # overlay, instrumentation and build settings before prewarming both builds.
    keep = ("PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "USERPROFILE",
            "LOCALAPPDATA", "APPDATA", "GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT")
    env = {k: os.environ[k] for k in keep if k in os.environ}
    env.update(GOENV="off", GOTOOLCHAIN="local", GOWORK=str(root / "go.work"),
               GOFLAGS="-mod=readonly", TEMP=str(temp), TMP=str(temp))
    cli = root / "cmd/graymatter"
    module = subprocess.check_output(
        ["go", "list", "-m", "-f", "{{.Dir}}", "github.com/angelnicolasc/graymatter"],
        cwd=cli, env=env, text=True)
    require(Path(module.strip()).samefile(root), "CLI resolved a different library")
    subprocess.run(["go", "build", "-o", bench, "./benchmarks/hook_latency"], cwd=root, env=env, check=True)
    subprocess.run(["go", "build", "-o", temp / "warm.exe", "."], cwd=cli, env=env, check=True)
    env["GOPROXY"] = "off"
    return env


def execute(root, bench, env, temp, prefix, row):
    temp.mkdir()
    env = dict(env, TEMP=str(temp), TMP=str(temp))
    with (OUT / f"{prefix}.stdout.txt").open("wb", buffering=0) as stdout, \
            (OUT / f"{prefix}.stderr.txt").open("wb") as stderr, \
            subprocess.Popen([bench], cwd=root, env=env, stdout=subprocess.PIPE, stderr=stderr) as proc:
        # The benchmark writes its first line after building the embedded CLI.
        # Capture that exact binary before the benchmark removes it on exit.
        first = proc.stdout.readline()
        stdout.write(first)
        try:
            if first:
                files = list(temp.glob("graymatter-hook-latency-*/graymatter-hooklatency.bin"))
                if len(files) == 1:
                    row["cli_sha256"] = digest(files[0])
        finally:
            for line in proc.stdout:
                stdout.write(line)
            row["exit"] = proc.wait()


def read_report(prefix, row):
    lines = (OUT / f"{prefix}.stdout.txt").read_text(encoding="utf-8").splitlines()
    err = (OUT / f"{prefix}.stderr.txt").read_text(encoding="utf-8").strip()
    failures = [line.strip() for line in lines if "FAIL" in line]
    breaches = [line.strip() for line in lines if "BREACH" in line]
    row.update(median_or_scaling_excesses=failures, p99_excesses=breaches)
    expected = (f"hook_latency: {len(failures)} hook gate(s) breached "
                "(median deltas and normalized scaling; p99 checks reported separately)")
    if row["exit"] or err:
        if row["exit"] != 1 or not failures or err != expected:
            row["status"] = "functional or execution error"
            return
    require("cli_sha256" in row, "missing CLI digest")
    require(lines[1] == "policies: native, lexical; stores: 500 and 10000 project facts, empty shared namespace"
            and lines[2] == "per cell: one daemon-cold prompt, 3 warm-up + 12 measured process runs per event",
            "unexpected sampling plan")
    report = iter(line.strip() for line in lines[5:] if line.strip())
    cells = row["cells"] = {}
    for policy in ("native", "lexical"):
        for size in (500, 10000):
            require(next(report) == f"policy={policy} facts={size}", "missing cell")
            cold = re.fullmatch(r"daemon-cold user-prompt internal +([\d.]+)ms · wall +([\d.]+)ms "
                                r"\(one observation; no cold gate\)", next(report))
            require(cold, "missing cold prompt")
            warm = {}
            for event in ("user-prompt", "pre-compact", "session-end"):
                values = re.fullmatch(event + r" +internal med +([\d.]+)ms · p99 +([\d.]+)ms · "
                                      r"wall med +([\d.]+)ms · wall p99/max +([\d.]+)ms(.*)", next(report))
                require(values, "incomplete warm report")
                warm[event] = dict(zip(METRICS, map(float, values.groups()[:4])))
                if event == "pre-compact":
                    require(not values[5], "unexpected baseline suffix")
                else:
                    delta = re.fullmatch(r" · delta\(med\) ([+-][\d.]+)ms ≤ 200ms (ok|FAIL) · "
                                         r"extra delta\(p99\) ([+-][\d.]+)ms (ok|BREACH)", values[5])
                    require(delta, "missing internal deltas")
            # Use the benchmark's own internal deltas, computed before rounding.
            # Wall deltas are differences of the reported values at 0.1 ms precision.
            difference = {k: round(warm["session-end"][k] - warm["pre-compact"][k], 1) for k in METRICS}
            difference.update(internal_median=float(delta[1]), internal_p99=float(delta[3]))
            cells[f"{policy}-{size}"] = {
                "cold_prompt_ms": {"internal": float(cold[1]), "wall": float(cold[2])},
                "warm_ms": warm, "end_minus_pre_ms": difference,
            }
    for label in ("native Recall in-process", "native full hook (median)", "lexical full hook (median)"):
        line = next(report)
        require(line.startswith("scaling " + label) and line.endswith(("· ok", "· FAIL")),
                "missing scaling report")
    for size in (500, 10000):
        require(next(report).startswith(f"lexical minus native, {size} facts:"), "missing policy report")
    require(next(report) == f"additional p99 checks: {len(breaches)} breach(es); observational with 12 samples per cell",
            "incomplete p99 report")
    if not failures:
        require(next(report) == "all hook gates hold", "missing success line")
    require(next(report, None) is None and bool(row["exit"]) == bool(failures), "unexpected report ending")
    row["status"] = "budget only" if failures else "complete"


def compare(left, right):
    pair = {r["revision"]: r for r in (left, right)}
    control, provider = pair["C"], pair["P"]
    changes = {}
    for cell in control["cells"]:
        c = control["cells"][cell]["end_minus_pre_ms"]
        p = provider["cells"][cell]["end_minus_pre_ms"]
        changes[cell] = {k: round(p[k] - c[k], 1) for k in METRICS}
    return {"control": control["position"], "provider": provider["position"],
            "change_in_end_minus_pre_ms": changes}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--go", choices=("1.25", "1.26.12"), required=True)
    parser.add_argument("--order", choices=("CPPC", "PCCP"), required=True)
    parser.add_argument("--load", choices=("idle", "loaded"), required=True)
    args = parser.parse_args()
    checkouts(args.go, latency=True)
    require(os.name == "nt", "expected a Windows runner")
    wait = process_barrier()
    count = 2 if args.load == "loaded" else 0
    rows = []
    block = {
        "go": args.go, "order": args.order, "load": args.load, "cpu_workers": count,
        "image": os.environ["ImageOS"], "image_version": os.environ["ImageVersion"],
        "cpu": os.environ["PROCESSOR_IDENTIFIER"], "logical_processors": os.cpu_count(),
        "bench_sha256": {}, "runs": rows, "pairs": [],
    }
    sources = {digest(p / "benchmarks/hook_latency/main.go") for p in PRODUCTS.values()}
    require(len(sources) == 1, "benchmark or corpus changed")
    for path in ("go.work", "go.mod", "cmd/graymatter/go.mod"):
        require(len({digest(p / path) for p in PRODUCTS.values()}) == 1, f"build input differs: {path}")
    block["benchmark_source_sha256"] = sources.pop()
    with tempfile.TemporaryDirectory() as folder:
        work = Path(folder)
        builds = {}
        for label, root in PRODUCTS.items():
            bench = work / f"{label}.exe"
            env = prepare(root, bench, work)
            builds[label] = bench, env
            block["bench_sha256"][label] = digest(bench)
        block["before"] = wait()
        write("block.json", block)
        for position, label in enumerate(args.order, start=1):
            prefix = f"{position}-{label}"
            row = {"position": position, "revision": label, "status": "incomplete"}
            rows.append(row)
            write("block.json", block)
            try:
                with background(prefix, count):
                    row["start_ns"] = time.time_ns()
                    execute(PRODUCTS[label], *builds[label], work / prefix, prefix, row)
                    row["end_ns"] = time.time_ns()
                read_report(prefix, row)
            except Exception as error:
                row["error"] = repr(error)
            finally:
                write("block.json", block)
                row["after"] = wait()
                write("block.json", block)
        for i in (0, 2):
            pair = rows[i:i + 2]
            if all(r["status"] in ("complete", "budget only") for r in pair):
                block["pairs"].append(compare(*pair))
        write("block.json", block)
        require(len(block["pairs"]) == 2, "incomplete block, see block.json and raw output")


if __name__ == "__main__":
    main()
