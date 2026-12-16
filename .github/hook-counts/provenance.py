"""Verify the clean product revisions and the frozen measurement inputs."""

from hashlib import sha256
import json
import os
import subprocess

from run import HERE, MANIFEST, OUT, TOOLS, digest, git, identity, require, save


SPEC = json.loads((HERE / "comparison.json").read_bytes())
PIN = SPEC["inventory"]
REFERENCE = PIN["commit"]
WORKFLOW = ".github/workflows/hook-counts.yml"
INVENTORY = ".github/hook-counts/inventory"
PRODUCTS = {name: TOOLS.parent / name for name in ("control", "handshake", "provider")}


def blob(name, expected):
    # Git preserves the original bytes even on a checkout with CRLF conversion.
    data = subprocess.check_output(["git", "cat-file", "blob", f"{REFERENCE}:{name}"], cwd=TOOLS)
    require(sha256(data).hexdigest() == expected, f"checksum mismatch for {name}")
    return json.loads(data)


def checkouts(go, *, latency=False):
    OUT.mkdir()
    tools = identity(TOOLS)
    names = ("control", "provider") if latency else PRODUCTS.keys()
    products = {name: identity(PRODUCTS[name]) for name in names}
    require(SPEC["mode"] == "compare" and tools["commit"] == os.environ["GITHUB_SHA"],
            "wrong comparison revision")
    require(all(value == SPEC[name] for name, value in products.items()), "wrong product revision")
    require(all(MANIFEST["product"][k] == v for k, v in products["control"].items()),
            "baseline manifest mismatch")
    require(git(TOOLS, "rev-parse", "HEAD~3") == REFERENCE and
            git(TOOLS, "rev-parse", REFERENCE + "^{tree}") == PIN["tree"], "wrong inventory ancestor")
    require(git(TOOLS, "rev-parse", f"HEAD:{INVENTORY}") ==
            git(TOOLS, "rev-parse", f"{REFERENCE}:{INVENTORY}"), "inventory changed")
    index = blob(f"{INVENTORY}/index.json", PIN["index_sha256"])
    require(index["product"] == products["control"] and len(index["rows"]) == 48 and
            len(index["cells"]) == 6, "wrong control inventory")

    label = os.environ["RUNNER_LABEL"]
    cell = f"{label}-go{go}"
    entry = index["cells"][cell]
    checks = blob(f"{INVENTORY}/{entry['checksums']}", entry["checksums_sha256"])
    stamp = blob(f"{INVENTORY}/{entry['identity']}", checks["identity.json"])
    actual = subprocess.check_output(["go", "env", "GOVERSION", "GOOS", "GOARCH"], text=True).splitlines()
    require(stamp["go"] == actual and stamp["matrix"] == [label, go], "toolchain or runner changed")
    require(stamp["instrument"] == index["instrument"] and stamp["product"] == products["control"]
            and int(stamp["run"]) == index["run_id"] and int(stamp["attempt"]) == index["attempt"],
            "wrong measurement origin")
    require(digest(HERE / "manifest.json") == stamp["manifest"], "baseline manifest changed")
    for name, expected in stamp["sources"].items():
        require(digest(HERE / name) == expected, f"instrument changed: {name}")
    previous = subprocess.check_output(["git", "cat-file", "blob", f"{REFERENCE}:{WORKFLOW}"], cwd=TOOLS)
    if os.name == "nt":
        previous = previous.replace(b"\n", b"\r\n")
    require(sha256(previous).hexdigest() == stamp["workflow"], "baseline workflow changed")
    inputs = [HERE / "comparison.json", HERE / "provider-sites.json", *HERE.glob("*.py")]
    save("provenance.json", {
        "instrument": tools, "products": products, "inventory": PIN, "baseline": stamp,
        "matrix": [label, go], "go": actual, "run": os.environ["GITHUB_RUN_ID"],
        "attempt": os.environ["GITHUB_RUN_ATTEMPT"], "workflow": digest(TOOLS / WORKFLOW),
        "comparison": {p.name: digest(p) for p in inputs},
    })
    return index, cell, checks, stamp
