"""Reproduce the control, then compare both builds with the pinned receipts."""

import json
import os
from pathlib import Path
import subprocess
import tempfile

from compare import check_sites, compare_row
from provenance import INVENTORY, PRODUCTS, SPEC, blob, checkouts
import run
from run import HERE, MANIFEST, OUT, TOOLS, digest, identity, require, save


def references(index, cell, checks):
    rows = {}
    for entry in index["rows"]:
        if entry["cell"] != cell:
            continue
        name = f"{entry['profile']}-{entry['event']}.json"
        require(entry["receipt"] == f"{cell}/{name}" and checks[name] == entry["sha256"],
                "receipt index mismatch")
        row = blob(f"{INVENTORY}/{cell}/{name}", checks[name])
        require((row["profile"], row["event"]) == (entry["profile"], entry["event"]),
                "receipt identity mismatch")
        for role in run.ROLES:
            callers = [row["roles"][source] for source in index["callers"][role]]
            require(entry["roles"][role] == {
                "N": sum(record[index["N"]] for record in callers),
                "Q": sum(record[index["Q"]] for record in callers),
                "permitted_delta": row["roles"][role]["permitted_delta"],
            }, f"inconsistent pinned counts for {name}/{role}")
        rows[name] = row
    require(len(rows) == 8, "incomplete reference cell")
    return rows


def build_handshake(work, generator, control):
    # Reuse the exact executable that generated the control overlay.
    product = PRODUCTS["handshake"]
    workspace = work / "go.work"
    roots = [product, product / "cmd/graymatter", HERE]
    workspace.write_text("go 1.25.5\n" + "".join("use " + json.dumps(str(p)) + "\n" for p in roots),
                         encoding="utf-8")
    env = dict(os.environ, GOWORK=str(workspace), GOFLAGS="-mod=readonly -trimpath -buildvcs=false")
    binary = work / "graymatter.exe"
    require(digest(generator) == control["generator"], "generator changed")
    try:
        subprocess.run([generator, work, binary], cwd=product, env=env, check=True)
    finally:
        for name in ("sites.json", "sources.json", "declarations.json"):
            if (work / name).exists():
                (run.OUT / name).write_bytes((work / name).read_bytes())
    declarations = json.loads((work / "declarations.json").read_bytes())
    prefix = "github.com/angelnicolasc/graymatter/cmd/graymatter/internal/"
    require(all(prefix + name in declarations for name in ["daemon.Run", *MANIFEST["absent"]]),
            "missing handshake declarations")
    save("identity.json", dict(control, product=identity(product), binary=digest(binary),
                               sites=digest(run.OUT / "sites.json"),
                               product_sources=digest(run.OUT / "sources.json")))
    return binary


def collect(binary, references, sites, control):
    rows = {}
    raw = run.OUT / "observations"
    raw.mkdir()
    for profile in MANIFEST["profiles"]:
        for event, spec in MANIFEST["events"].items():
            name = f"{profile}-{event}.json"
            print(run.OUT.name, profile, event, flush=True)
            with tempfile.TemporaryDirectory(dir=None if os.name == "nt" else "/tmp") as case, \
                    run.provider(profile) as server:
                calls, effect = run.measure(binary, Path(case).resolve(), server, event, spec)
            save(Path("observations") / name, {"calls": calls, "effect": effect})
            if control:
                rows[name] = {"profile": profile, "event": event, "effect": effect,
                              "roles": run.summarize(calls, spec, sites, profile)}
            else:
                rows[name] = compare_row(references[name], calls, effect, sites)
            save(name, rows[name])
    run.complete(rows)
    if control:
        for name, row in rows.items():
            require(row == references[name], f"control drift in {name}")


def main():
    index, cell, checks, baseline = checkouts(os.environ["GO_VERSION"])
    pinned = references(index, cell, checks)
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp).resolve()
        run.PRODUCT = PRODUCTS["control"]
        run.OUT = OUT / "control"
        run.OUT.mkdir()
        control = run.build(work)
        stamp = json.loads((run.OUT / "identity.json").read_bytes())
        for field in ("generator", "sources", "manifest", "product_sources", "sites", "binary"):
            require(stamp[field] == baseline[field], f"control mismatch: {field}")
        sites = json.loads((run.OUT / "sites.json").read_bytes())
        collect(control, pinned, sites, True)

        run.OUT = OUT / "handshake"
        run.OUT.mkdir()
        other = work / "handshake"
        other.mkdir()
        handshake = build_handshake(other, work / "generator.exe", stamp)
        actual = json.loads((run.OUT / "sites.json").read_bytes())
        check_sites(sites, actual)
        collect(handshake, pinned, actual, False)
        require(identity(TOOLS) == stamp["instrument"] and
                all(identity(path) == SPEC[name] for name, path in PRODUCTS.items()),
                "checkout changed during comparison")
    run.OUT = OUT
    save("comparison.json", {"cell": cell, "matched": sorted(pinned),
                             "checksums": {k: digest(OUT / k / "complete.json") for k in PRODUCTS}})


if __name__ == "__main__":
    main()
