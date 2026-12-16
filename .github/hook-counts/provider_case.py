"""Verify provider selection on reopen before measuring the same hook event."""

from hashlib import sha256
import json
import subprocess

from run import AGENT, PROJECT, QUERY, SESSION, SHARED, environment, require


# Keep the event window and functional checks identical to run.measure. Only
# preparation and provider health checks differ for a store with a known family.
def measure(binary, root, server, event, spec, profile, preparation):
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
        require(h.get("provider_family") == profile and h.get("guard_state") == "adopted",
                "daemon did not adopt the stored provider family")

    cli("--no-daemon", "remember", AGENT, PROJECT)
    initial = server.probes
    preparation["initial_probes"] = initial
    require(initial > 0 and not server.invalid, "missing initial provider selection")
    cli("--no-daemon", "remember", "--shared", SHARED)
    preparation["reopen_probes"] = server.probes - initial
    if server.key:
        require(server.probes == initial, "unexpected local model probe on direct reopen")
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
        ready = server.probes
        preparation["daemon_probes"] = ready - probes
        if server.key:
            require(ready == probes and not server.invalid, "unexpected local model probe on daemon reopen")
        else:
            require(ready > probes and not server.invalid, "daemon did not select the fixture provider")
        health()
        before = server.calls
        cli("recall", AGENT, "Cobalt provider check")
        require(server.calls > before and not server.invalid, "daemon did not use the local service")
        preparation["verification_probes"] = server.probes - ready
        if server.key:
            require(server.probes == initial, "unexpected local model probe during provider verification")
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
