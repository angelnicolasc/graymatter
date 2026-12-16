"""Build an isolated overlay and collect one receipt per hook and profile."""

from collections import Counter
from contextlib import contextmanager
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import threading


HERE = Path(__file__).resolve().parent
TOOLS = HERE.parents[1]
PRODUCT = TOOLS.parent / "product"
OUT = TOOLS.parent / "receipts"
MANIFEST = json.loads((HERE / "manifest.json").read_bytes())
AGENT = "hookbench"
SESSION = "hook-session"
PROJECT = "Cobalt project notes"
SHARED = "Cobalt shared notes"
QUERY = "Cobalt notes"
ROLES = ("client", "daemon", "child")


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def save(name, value):
    (OUT / name).write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def digest(path):
    return sha256(path.read_bytes()).hexdigest()


def git(root, *args):
    return subprocess.check_output(["git", *args], cwd=root, text=True).strip()


def identity(root):
    require(not git(root, "status", "--porcelain"), "dirty checkout")
    return {"commit": git(root, "rev-parse", "HEAD"), "tree": git(root, "rev-parse", "HEAD^{tree}")}


def build(work):
    product = identity(PRODUCT)
    tools = identity(TOOLS)
    spec = MANIFEST["product"]
    require(MANIFEST["mode"] == "baseline" and all(spec[k] == v for k, v in product.items()),
            "wrong product revision")
    require(tools["commit"] == os.environ["GITHUB_SHA"], "wrong instrument revision")
    go = subprocess.check_output(["go", "env", "GOVERSION", "GOOS", "GOARCH"], text=True).splitlines()
    version = os.environ["GO_VERSION"]
    require(re.fullmatch(r"go1\.25\.\d+", go[0]) if version == "1.25" else go[0] == "go" + version,
            "wrong Go toolchain")
    files = ["go.mod", "main.go", "observer/observer.go", "run.py"]
    stamp = {
        "instrument": tools, "product": product, "go": go, "matrix": [os.environ["RUNNER_LABEL"], version],
        "run": os.environ["GITHUB_RUN_ID"], "attempt": os.environ["GITHUB_RUN_ATTEMPT"],
        "manifest": digest(HERE / "manifest.json"),
        "workflow": digest(HERE.parent / "workflows/hook-counts.yml"),
        "sources": {f: digest(HERE / f) for f in files},
    }
    save("identity.json", stamp)
    # The auxiliary workspace lives outside both immutable checkouts.
    workspace = work / "go.work"
    roots = [PRODUCT, PRODUCT / "cmd/graymatter", HERE]
    workspace.write_text("go 1.25.5\n" + "".join("use " + json.dumps(p.as_posix()) + "\n" for p in roots),
                         encoding="utf-8")
    env = dict(os.environ, GOWORK=str(workspace), GOFLAGS="-mod=readonly -trimpath -buildvcs=false")
    generator = work / "generator.exe"
    binary = work / "graymatter.exe"
    subprocess.run(["go", "build", "-o", generator, "."], cwd=HERE, env=env, check=True)
    try:
        subprocess.run([generator, work, binary], cwd=PRODUCT, env=env, check=True)
    finally:
        for name in ("sites.json", "sources.json"):
            if (work / name).exists():
                (OUT / name).write_bytes((work / name).read_bytes())
    declarations = json.loads((work / "declarations.json").read_bytes())
    prefix = "github.com/angelnicolasc/graymatter/cmd/graymatter/internal/"
    require(prefix + "daemon.Run" in declarations and
            all(prefix + name not in declarations for name in MANIFEST["absent"]),
            "unexpected baseline declarations")
    require(identity(PRODUCT) == product and identity(TOOLS) == tools, "checkout changed")
    stamp.update(generator=digest(generator), binary=digest(binary), sites=digest(OUT / "sites.json"),
                 product_sources=digest(OUT / "sources.json"))
    save("identity.json", stamp)
    return binary


class Embeddings(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def respond(self, code, data):
        body = json.dumps(data).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        s = self.server
        if self.path != "/api/tags" or "Authorization" in self.headers:
            s.invalid = True
            return self.respond(400, {})
        s.probes += 1
        self.respond(503 if s.key else 200, {"models": [{"name": "nomic-embed-text"}]})

    def do_POST(self):
        s = self.server
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        auth = self.headers.get("Authorization")
        if s.key:
            valid = (self.path == "/v1/embeddings" and auth == "Bearer " + s.key
                     and body.get("model") == "text-embedding-3-small"
                     and isinstance(body.get("input"), list) and len(body["input"]) == 1)
            value = body["input"][0] if valid else None
        else:
            valid = (self.path == "/api/embeddings" and auth is None
                     and body.get("model") == "nomic-embed-text")
            value = body.get("prompt")
        if not valid or not isinstance(value, str) or (s.expected is not None and value != s.expected):
            s.invalid = True
            return self.respond(400, {})
        s.calls += 1
        item = {"embedding": [1.0] + [0.0] * (s.dims - 1)}
        self.respond(200, {"data": [item]} if s.key else item)


@contextmanager
def provider(profile):
    with ThreadingHTTPServer(("127.0.0.1", 0), Embeddings) as server:
        server.key = secrets.token_hex(32) if profile == "openai" else ""
        server.dims = 1536 if server.key else 768
        server.probes = server.calls = 0
        server.invalid = False
        server.expected = None
        worker = threading.Thread(target=server.serve_forever)
        worker.start()
        try:
            yield server
        finally:
            server.shutdown()
            worker.join()


def environment(root, server):
    env = {k: os.environ[k] for k in ("PATH", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT") if k in os.environ}
    for name in ("HOME", "USERPROFILE", "TEMP", "TMP", "TMPDIR", "APPDATA", "LOCALAPPDATA"):
        env[name] = str(root)
    addr = "127.0.0.1:" + str(server.server_port)
    env.update(HOOK_TRACE_DIR=str(root), HOOK_EMBEDDINGS_ADDR=addr,
               GRAYMATTER_OLLAMA_URL="http://" + addr, OPENAI_BASE_URL="http://" + addr + "/v1")
    if server.key:
        env["OPENAI_API_KEY"] = server.key
    return env


def measure(binary, root, server, event, spec):
    project, store = root / AGENT, root / "store"
    project.mkdir()
    store.mkdir()
    env = environment(root, server)
    command = [binary, "--dir", store]

    def cli(*args, payload=None):
        process = subprocess.run(command + list(args), cwd=project, capture_output=True,
                                 env=dict(env, HOOK_TRACE_ROLE="client" if payload else ""),
                                 input=json.dumps(payload).encode() if payload else b"")
        if process.returncode != 0:
            # Never forward raw diagnostics, request bodies or credentials.
            raise RuntimeError("CLI failed at " + args[0] + " with exit " + str(process.returncode))
        if payload:
            require(not process.stderr, "unexpected hook diagnostic")
        return process.stdout.decode().replace("\r\n", "\n")

    def health():
        h = json.loads(cli("doctor", "--embeddings", "--json"))
        require(h["source"] == "daemon" and h["embed_dims"] == server.dims
                and h["facts_with_vector"] == h["live_facts"] == 2 and h["vector_index"]["state"] == "built"
                and h["degraded_facts"] == h["pending_vectors"] == 0, "unhealthy fixture")

    cli("--no-daemon", "remember", AGENT, PROJECT)
    cli("--no-daemon", "remember", "--shared", SHARED)
    require(server.calls >= 2 and server.probes > 0 and not server.invalid, "provider did not embed both facts")
    probes = server.probes
    daemon = subprocess.Popen(command + ["daemon", "run", "--idle-exit", "0"], cwd=project,
                              env=dict(env, HOOK_TRACE_ROLE="daemon"), stdin=subprocess.DEVNULL,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    active = root / "active"
    try:
        for line in daemon.stderr:
            if b"graymatter daemon ready:" in line and f"pid={daemon.pid} ".encode() in line:
                break
        else:
            raise RuntimeError("daemon did not signal readiness")
        require(server.probes > probes and not server.invalid, "daemon did not select the fixture provider")
        health()
        before = server.calls
        cli("recall", AGENT, "Cobalt provider check")
        require(server.calls > before and not server.invalid, "daemon did not use the local service")
        require(not (store / "open-progress.json").exists(), "unfinished store opening")
        payload = {"cwd": str(project), "session_id": SESSION, "hook_event_name": event}
        if event == "UserPromptSubmit":
            payload["prompt"] = QUERY
        recall = spec["effect"] in ("recall", "query")
        server.expected = payload.get("prompt", "") if recall else None
        before = server.calls
        active.touch(exist_ok=False)
        output = cli("hooks", "run", spec["command"], payload=payload)
        calls = {}
        for role in ("client", "child"):
            path = root / (role + ".json")
            require(path.exists() == bool(spec[role]), "missing or unexpected participant")
            calls[role] = json.loads(path.read_bytes()) if path.exists() else []
            require(sum(e["Operation"] == "connect" for e in calls[role]) == spec[role],
                    "connection graph changed")
        for _ in range(spec["client"] + spec["child"]):
            require(daemon.stdout.readline().strip() == b"connection closed", "incomplete RPC connection")
        active.unlink()
        server.expected = None
        if recall:
            require(server.calls > before and not server.invalid, "missing or incorrect query")
        require(daemon.poll() is None, "daemon exited during event")
        health()
        checkpoints = json.loads(cli("--json", "checkpoint", "list", AGENT)) or []
        require("daemon: stopped" in cli("daemon", "stop"), "shutdown not acknowledged")
        require(daemon.wait() == 0, "daemon failed")
    finally:
        if daemon.poll() is None:
            daemon.kill()
            daemon.wait()
        daemon.stdout.close()
        daemon.stderr.close()

    calls["daemon"] = json.loads((root / "daemon.json").read_bytes())
    require(not server.invalid, "unexpected provider request")
    log = json.loads((store / "hooks.log").read_bytes())
    require(log["event"] == spec["command"] and log["outcome"] == "ok" and log["agent"] == AGENT
            and log["session"] == SESSION and log["detail"] == ("injected" if recall else "checkpointed"),
            "unexpected hook outcome")
    expected = (f'[GrayMatter hook recall ran for agent_id="{AGENT}".]\n## Memory\n- {PROJECT}\n\n'
                f'## Shared memory (project-wide)\n- {SHARED}\n')
    require(output == (expected if recall else ""), "unexpected hook output")
    recorded = store / "hooks/state.json"
    require(recorded.exists() == (event == "UserPromptSubmit"), "unexpected prompt state")
    if recorded.exists():
        name = "last_block_sha256:v2:" + AGENT + ":" + sha256(SESSION.encode()).hexdigest()
        value = "1:" + sha256(output.removesuffix("\n").encode()).hexdigest()
        require(json.loads(recorded.read_bytes()) == {name: value}, "incorrect prompt state")
    require(len(checkpoints) == int(not recall), "unexpected checkpoint count")
    if checkpoints:
        cp = checkpoints[0]
        state = {"source": "hooks", "event": spec["command"], "session_id": SESSION}
        require(cp["agent_id"] == AGENT and cp["state"] == cp["metadata"] == state, "wrong checkpoint")
    return calls, {"stdout": ["agent_marker", "project_fact", "shared_fact"] if recall else [],
                   "outcome": log["outcome"], "detail": log["detail"], "checkpoints": len(checkpoints),
                   "consolidated": bool(spec["child"]), "dimensions": server.dims,
                   "query_verified": recall, "prompt_recorded": recorded.exists()}


def summarize(calls, spec, sites, profile):
    # Initial connections come from the graph. Ordinary pings come from
    # the measured requests, including the child's readiness check.
    result = {}
    for role in ROLES:
        items = calls[role]
        require(all(e["Site"] in sites for e in items), "unmapped operation")
        operations = Counter(e["Operation"] for e in items)
        rpc = Counter(e["Target"] for e in items if e["Operation"] == "rpc")
        files = {}
        for filename in sorted({"store/config.salt", "store/kg.auto"} |
                               {e["Target"] for e in items if e["Operation"] in ("open", "read", "stat", "lstat")}):
            files[filename] = {op: sum(e["Operation"] == op and e["Target"] == filename for e in items)
                               for op in ("open", "read", "stat", "lstat")}
        require(not any(files["store/config.salt"].values()) and not operations["hmac"],
                "unexpected baseline credential work")
        require(not any(files["store/kg.auto"].values()), "unexpected marker lookup")
        require(operations["process"] == (spec["child"] if role == "client" else 0), "launch mismatch")
        require(operations["served"] == (spec["client"] + spec["child"] if role == "daemon" else 0),
                "connection close mismatch")
        q = spec.get(role, 0)
        n = rpc["GrayMatter.Ping"]
        require(operations["connect"] == q and (n >= q if q else n == 0), "missing initial ping")
        if role == "client":
            require(files.get("store/gray.db", {}).get("lstat", 0) >= 1, "missing root callback")
            if spec["effect"] in ("query", "recall"):
                require(rpc["GrayMatter.RecallForHooksWithSubjects"] == 2 and rpc["GrayMatter.SubjectIssues"] == 1,
                        "incomplete recall")
            else:
                require(rpc["GrayMatterHost.CheckpointSave"] == 1, "missing checkpoint request")
        if role == "child" and q:
            require(rpc["GrayMatter.Consolidate"] == 1, "missing maintenance request")
        result[role] = {
            "initial_connections": q, "ordinary_pings": n, "rpc": rpc, "files": files,
            "hmac": operations["hmac"], "processes": operations["process"],
            "connections": operations["connect"], "completed_connections": operations["served"],
            "salt_bytes": sum(e["SaltBytes"] for e in items),
            "absent": dict.fromkeys(MANIFEST["absent"], 0),
            "operations": items,
        }
    # These are proposed deltas for review. They never alter observations.
    for role, record in result.items():
        callers = [result["client"], result["child"]] if role == "daemon" else [record]
        n = sum(c["ordinary_pings"] for c in callers)
        q = sum(c["initial_connections"] for c in callers)
        keyed = profile == "openai"
        salt = n + (q if keyed else 0) if role == "daemon" else (2 * q if keyed else 0)
        record["permitted_delta"] = {
            "ping": q if keyed and role != "daemon" else 0,
            "config.salt": dict.fromkeys(("open", "read", "stat", "lstat"), salt),
            "salt_bytes": 32 * salt, "hmac": (n + q if role == "daemon" else q) if keyed else 0,
            "other": 0,
        }
    return result


def complete(rows):
    # Give absent callers and unused files the same schema as active ones.
    require(len(rows) == 8, "incomplete cell")
    records = [record for row in rows.values() for record in row["roles"].values()]
    methods = {key for record in records for key in record["rpc"]}
    files = {key for record in records for key in record["files"]}
    for record in records:
        for method in methods:
            record["rpc"].setdefault(method, 0)
        for filename in files:
            record["files"].setdefault(filename, dict.fromkeys(("open", "read", "stat", "lstat"), 0))
    for name, row in rows.items():
        save(name, row)
    save("complete.json", {p.name: digest(p) for p in OUT.glob("*.json")})


def main():
    OUT.mkdir()
    require(set(MANIFEST["profiles"]) == {"ollama", "openai"} and len(MANIFEST["profiles"]) == 2,
            "incomplete profiles")
    require(set(MANIFEST["events"]) == {"SessionStart", "UserPromptSubmit", "PreCompact", "SessionEnd"},
            "incomplete event matrix")
    with tempfile.TemporaryDirectory() as tmp:
        binary = build(Path(tmp).resolve())
        sites = json.loads((OUT / "sites.json").read_bytes())
        rows = {}
        temp = None if os.name == "nt" else "/tmp"
        for profile in MANIFEST["profiles"]:
            for event, spec in MANIFEST["events"].items():
                print(profile, event, flush=True)
                with tempfile.TemporaryDirectory(dir=temp) as case, provider(profile) as server:
                    calls, effect = measure(binary, Path(case).resolve(), server, event, spec)
                    name = f"{profile}-{event}.json"
                    rows[name] = {
                        "profile": profile, "event": event, "effect": effect,
                        "roles": summarize(calls, spec, sites, profile),
                    }
                    save(name, rows[name])
        complete(rows)


if __name__ == "__main__":
    main()
