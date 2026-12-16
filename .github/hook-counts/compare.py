"""Compare a handshake event with the pinned receipt for the same matrix cell."""

from collections import Counter
from copy import deepcopy


MODULE = "github.com/angelnicolasc/graymatter"
DIRECTORY = "cmd/graymatter/internal/daemon"
DAEMON = MODULE + "/" + DIRECTORY
READ = DAEMON + ".readConfigSalt"
FINGERPRINT = f"({DAEMON}.configSalt).fingerprint"
SHARED = f"(*{MODULE}/pkg/memory/rpc.Client).CallService|net/rpc.Client.Go#1"
PING = "GrayMatter.Ping"
SALT = "store/config.salt"
SALT_APIS = {"lstat": "os.Lstat", "open": "os.Open", "stat": "os.File.Stat", "read": "io.ReadFull"}


def check_sites(baseline, actual):
    """Require the full map, including sites outside the steady-state window."""
    expected = baseline.copy()
    previous = DAEMON + ".kgAutoEnabled|os.Stat#1"
    if previous not in expected:
        raise RuntimeError("missing baseline marker site")
    del expected[previous]

    def add(function, api, kind, source="config_salt.go"):
        code = f"{function}|{api}#1"
        if code in expected:
            raise RuntimeError(f"duplicate site {code}")
        expected[code] = {
            "Package": DAEMON, "Function": function, "API": api,
            "Operation": kind, "File": f"{DIRECTORY}/{source}",
        }

    add(DAEMON + ".kgAutoSelection", "os.Stat", "stat", "kg_sentinel.go")
    add(DAEMON + ".ensureConfigSalt", "os.CreateTemp", "open")
    add(FINGERPRINT, "crypto/hmac.New", "hmac")
    for operation, api in SALT_APIS.items():
        add(READ, api, "reader" if operation == "read" else operation)

    for code, metadata in expected.items():
        if actual.get(code) != metadata:
            raise RuntimeError(f"missing or changed site {code}")
    if len(actual) != len(expected):
        raise RuntimeError(f"{len(actual) - len(expected)} unexpected sites")


def operation(item):
    return item["Site"], item["Operation"], item["Target"], item["SaltBytes"]


def compare_role(label, baseline, items, sites):
    delta = baseline["permitted_delta"]
    if delta["other"] != 0:
        raise RuntimeError(f"{label}: unclassified allowance")
    expected = Counter(map(operation, baseline["operations"]))
    for op, api in SALT_APIS.items():
        expected[f"{READ}|{api}#1", op, SALT, 32 if op == "read" else 0] += delta["config.salt"][op]
    expected[FINGERPRINT + "|crypto/hmac.New#1", "hmac", "", 0] += delta["hmac"]
    refresh = (SHARED, "rpc", PING, 0)
    expected[refresh] += delta["ping"]

    # Compare complete tuples so neither a different call site nor two partial
    # reads can satisfy the expected count for a single 32-byte salt read.
    for item in items:
        if item.keys() != {"Site", "Operation", "Target", "SaltBytes"} or item["Site"] not in sites:
            raise RuntimeError(f"{label}: invalid operation or unknown site")
    observed = Counter(map(operation, items))
    for key, count in expected.items():
        if observed[key] != count:
            site, op, target, size = key
            raise RuntimeError(f"{label}: {site} {op} {target} ({size} bytes) "
                               f"expected {count}, got {observed[key]}")
    if observed.keys() - expected.keys():
        raise RuntimeError(f"{label}: unexpected operation, target or byte count")

    # The child also uses the shared RPC site for a readiness ping. Only a
    # ping between the two salt reads belongs to the configuration check.
    reads = refreshes = 0
    for item in items:
        if item["Operation"] == "read" and item["Target"] == SALT:
            reads += 1
        if operation(item) == refresh and reads == 1:
            refreshes += 1
    if refreshes != delta["ping"]:
        raise RuntimeError(f"{label}: wrong number of pings between salt reads")

    counts = Counter((e["Operation"], e["Target"]) for e in items)
    rpc = {name: counts["rpc", name] for name in baseline["rpc"]}
    files = {name: {op: counts[op, name] for op in ops} for name, ops in baseline["files"].items()}
    measured = {
        "rpc": rpc, "files": files, "hmac": counts["hmac", ""], "processes": counts["process", ""],
        "initial_connections": counts["connect", ""], "connections": counts["connect", ""],
        "completed_connections": counts["served", ""], "salt_bytes": sum(e["SaltBytes"] for e in items),
        "ordinary_pings": rpc[PING] - refreshes,
    }
    target = deepcopy(baseline)
    target["rpc"][PING] += delta["ping"]
    target["hmac"] += delta["hmac"]
    target["salt_bytes"] += delta["salt_bytes"]
    for op, amount in delta["config.salt"].items():
        target["files"][SALT][op] += amount
    for field, value in measured.items():
        if value != target[field]:
            raise RuntimeError(f"{label}: {field} differs from the pinned total plus its allowance")
    return dict(measured, operations=items, refresh_pings=refreshes, permitted_delta=delta)


def compare_row(reference, calls, effect, sites):
    label = f'{reference["profile"]}/{reference["event"]}'
    if effect != reference["effect"]:
        raise RuntimeError(f"{label}: functional result changed")
    if calls.keys() != reference["roles"].keys():
        raise RuntimeError(f"{label}: missing or unexpected role")
    roles = {role: compare_role(f"{label}/{role}", base, calls[role], sites)
             for role, base in reference["roles"].items()}
    return {"profile": reference["profile"], "event": reference["event"], "effect": effect, "roles": roles}
