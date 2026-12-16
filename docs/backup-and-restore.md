# Backup and restore

Run `graymatter --version` before you make a backup. The files you need
depend on which version will open the copy.

- **0.22.0** keeps facts, checkpoints and embeddings in `gray.db`. Keep
  `MEMORY.md` with it. When you open the copy with the same embedding
  model, GrayMatter rebuilds the native search index in memory.
- **0.21.0 and earlier** also need the matching `vectors/` directory.
  Without it, you can still find facts by keyword but miss them when
  searching by meaning ([#152](https://github.com/angelnicolasc/graymatter/issues/152)).

**Before upgrading**, [make a cold backup](#1-routine-backups) that includes
`vectors/`. The first time 0.22.0 opens your store for writing, it removes
that index. Keep the backup in a separate directory in case you need to
[go back to 0.21.0](#going-back-to-0210).

## What is in a data directory

Check the server command in your MCP client configuration and the commands in
your installed hooks. Look for `--dir` in each. A relative `--dir` is relative
to that process's working directory. Without `--dir`, a stdio server or hook
uses `.graymatter/` under `CLAUDE_PROJECT_DIR` when set. Otherwise a hook uses
the working directory in its event, if present, and both fall back to the
process's working directory. An HTTP server defaults to `.graymatter/` in its
own working directory.

The first line of `graymatter doctor` shows the data directory for that
invocation. Run it from the same working directory with the same `--dir` as
the server or hook. If the default comes from a project or hook event, run
it from that project directory. If the path it prints is relative, resolve it
from that directory. Use the absolute path as `--dir` for the commands below.
Check each store separately if the MCP server and hooks use different paths.

| Entry | What it is | In a backup |
|---|---|---|
| `gray.db` | Facts, embeddings, checkpoints and, from 0.22.0, compact copies of the vectors for faster startup | Yes |
| `MEMORY.md` | The marker `graymatter init` writes | Yes, if present |
| `kg.auto` | Enables automatic graph updates after `graymatter init --kg` | Yes, if present |
| `config.salt` | Random bytes used to compare API keys within this store | No. The daemon can generate a new salt after a restore. |
| `daemon.log` | A log | Optional |
| `graymatter.addr`, `graymatter.pid`, `graymatter.sock` | Belong to the running daemon | No, and never restore them |
| `vectors/` | The search index of 0.21.0 and earlier | Yes up to 0.21.0. No from 0.22.0 |
| `vectors.quarantine-*`, `vectors.trash-*` | Old search indexes set aside, waiting to be deleted | No |

From 0.22.0 nothing reads `vectors/`. The first writable open renames it to
`vectors.trash-*` and deletes it in the background. Exclude `vectors/`,
`vectors.quarantine-*` and `vectors.trash-*` from backups of 0.22.0 stores.

The daemon creates `config.salt` at startup if it's missing. The file holds
32 random bytes. On Unix, only its owner can read or write it. On Windows,
it inherits the directory's permissions. If you lose the file while the
daemon is running, a client that needs to compare keys can recreate it.
Diagnostics leave a missing salt alone.

Creating the file requires hard links. If creation fails or the file is
invalid or unreadable, clients skip key comparisons. Other
[configuration checks](integrations.md#sharing-a-daemon-across-projects)
still run. You can restore your facts and embeddings without the salt.

## 1. Routine backups

For a routine backup, copy the files while the store is closed. The CLI
has no backup command.

1. Close your clients and MCP servers. Disable hooks, services and
   automatic restarts that could reopen the store.
2. Note the process ID shown by `graymatter daemon status` and run
   `graymatter daemon stop`. Wait for the process to exit. In 0.21.0,
   `daemon: stopping` only confirms the request. Check that the process
   has exited before copying anything. A status of "not running" can also
   mean the client could not connect.
3. Copy the data directory to a separate location, excluding the entries
   marked "No" in the table above. For 0.21.0 or earlier, copy `vectors/`
   and `gray.db` together.
4. Once the copy is complete, restart your clients or proceed with the
   upgrade.

If you use the Go library, `Store.Backup` writes a consistent image of
`gray.db` from a read transaction while the store is open. In 0.22.0 that
image includes what you need for semantic search. In 0.21.0 it leaves out
`vectors/`. Prefer a cold copy for routine backups, especially if other
processes write to the store.

## 2. What makes up a complete store

With 0.22.0, `gray.db` contains the data you need for both keyword and
semantic search. You can use keyword search without an embedding provider.
For 0.21.0 and earlier, restore `gray.db` and `vectors/` from the same
backup. Mixing copies can leave search results out of date.

Keep `MEMORY.md` and `kg.auto` if present. They preserve initialization
and automatic graph settings when you restore the directory.

## 3. Restore

Restore into an empty directory. Keep the original until you've checked
the copy.

1. Copy the files for the version you plan to run. If you're rolling back,
   follow [Going back to 0.21.0](#going-back-to-0210) before starting any
   clients.
2. Check the embedding model and the environment of the process that will
   open the store. In automatic mode GrayMatter tries a reachable Ollama
   server first, then OpenAI if configured, then Voyage if configured.
   Otherwise it uses keyword search. Moving to a different machine can
   change that selection.
3. Start the same release with the restored directory and the original
   embedding model. In 0.22.0, first run `graymatter doctor --embeddings`.
   With the daemon running, this shows index coverage and identifies
   namespaces with mixed vector lengths. Without a daemon, the command
   inspects the stored facts.
4. Search for a familiar fact using different words. For example, if you
   saved "We store our invoices in Dropbox," try the following query.
   Replace `my-project` with your agent ID.

   ```bash
   graymatter recall my-project "Where can I find old bills?" --explain --json
   ```

   Find the expected fact in `facts` and check its `ranks.vector_rank`.
   A positive value confirms that vector search found it. A zero means
   another signal returned it. Check a saved checkpoint too if you use
   checkpoints.

A change in embedding dimensions can cause GrayMatter to generate new
embeddings for your facts. A query can only match vectors of the same
length. Vectors from different models can have the same length, so a
matching length alone cannot confirm that you chose the right model.

## 4. Moving to another machine

Follow the [restore steps](#3-restore) on the destination. Check the data
directory in each MCP client and hook, especially if a relative path or the
working directory changed. For transfers between Linux and Windows, keep
the original until you've verified both keyword and semantic search on the
destination. Cross-platform restores remain unverified.

If a service starts the daemon on the new machine, check the service's
environment, including its embedding model, endpoint and API key. A
backup doesn't set those values. Run `graymatter --dir /path/to/store doctor`
from each client project to check for differences with the running daemon.

## Upgrading, and going back

Make a [cold backup](#1-routine-backups) with 0.21.0 before you start
0.22.0. Keep the original backup untouched. Check that MCP servers, hooks
and containers all use the version you intend to run.

The first time you open the store for writing with an embedding provider,
0.22.0 saves a compact copy of each vector in `gray.db`. This can slow down
the first open. With 768-dimensional vectors, the database can grow by
about 4.2 KB per fact. Migration needs additional free space, especially on
Windows.

If free space runs low, GrayMatter keeps completed batches and reads the
remaining vectors from the facts, which takes longer. Run
`graymatter doctor --embeddings` while the daemon is running to see the
space needed and the space available. Free up space and reopen the store
for writing with an embedding provider to resume.

### While the store is opening

Use `graymatter status`, `graymatter daemon status` or
`graymatter doctor --embeddings` to check progress. After one second the
CLI prints an optimization or re-embedding notice on standard error. A
command waiting for the daemon can be interrupted without stopping the
daemon. With `--no-daemon`, interrupting the command also stops the work.

During optimization, `graymatter daemon stop` waits for the daemon to
start listening and then requests shutdown. During a change of embedding
provider, it requests cancellation. Before the change takes effect the
previous provider stays in place. After that point, a call in progress
can finish and the remaining work pauses. To resume, run a command such
as `graymatter recall my-project "project goals"` in the same data directory.
If you manage the daemon as a service, disable automatic restarts before
stopping it.

MCP can initialize while the store opens. Memory tools wait for the
store. During a long migration or re-embedding, a session hook may skip
context. If a hook reports that it could not save a fact, send it again
after the store opens. Hooks do not queue those writes.

### Going back to 0.21.0

**Restore the backup you made before upgrading.** Opening the upgraded
directory with 0.21.0 is unsupported. If you do, facts you added in 0.22.0
may still appear in keyword searches but have no vector rank. A search
using different words can miss them. If you open that directory again in
0.22.0, GrayMatter may have to rebuild every vector entry, which can delay
startup.

1. Close clients and disable hooks and services that could restart the
   daemon. Run `graymatter daemon stop` and wait for it to exit. Keep the
   upgraded directory intact so you can recover any facts you added or
   changed after the backup.
2. Restore the entire pre-upgrade backup in a **separate directory**.
   Keep `gray.db` and its matching `vectors/` together.
3. Point 0.21.0 and its clients at that directory. Check a fact by keyword
   and by meaning before you resume work.

## 5. Where to keep the store

Keep your live store and a backup outside your Git checkout. If your data
directory is inside the checkout, `git clean -fdx` can remove an untracked
store. A fresh clone cannot restore those files. Check the directory shown
by `graymatter doctor` before you clean or replace a checkout.

Use `graymatter export --format json` to read your facts. Importing that
file creates new facts without their original IDs, timestamps, pins or
relationships. To preserve that history, keep a complete database image.
Go callers can use `Store.Backup` and `RestoreLineageBackup`.
