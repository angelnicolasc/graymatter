# Backup and restore

This guide answers five questions: how to take a routine backup, what makes up
a complete store, how to restore one, how to move a store to another machine,
and where to keep it. The answers differ between versions. Run
`graymatter --version` to see which one you have.

Up to 0.21.0, the semantic search index lived in `vectors/`, next to
`gray.db`. Restoring `gray.db` alone kept every fact but could silently lose
semantic search ([#152]). Version 0.21.0 could repair missing vectors in
namespaces with a revision history. From 0.22.0, opening the store with an
embedding provider rebuilds the in-memory index from `gray.db`.
Keyword-only searches can use the store without rebuilding the index.

[#152]: https://github.com/angelnicolasc/graymatter/issues/152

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
| `gray.db` | Facts, their stored embeddings, checkpoints. From 0.22.0 also a copy of each fact's vector in a compact form, which only makes opening faster | Yes |
| `MEMORY.md` | The marker `graymatter init` writes | Yes |
| `daemon.log` | A log | Optional |
| `graymatter.addr`, `graymatter.pid`, `graymatter.sock` | Belong to the running daemon | No, and never restore them |
| `vectors/` | The search index of 0.21.0 and earlier | Yes up to 0.21.0. No from 0.22.0 |
| `vectors.quarantine-*`, `vectors.trash-*` | Old search indexes set aside, waiting to be deleted | No |

From 0.22.0 nothing reads `vectors/`. The first writable open renames it to
`vectors.trash-*` and deletes it in the background. Exclude `vectors/`,
`vectors.quarantine-*` and `vectors.trash-*` from backups of 0.22.0 stores.

## 1. Routine backups

No version has a backup command in the CLI. The procedure I support is a cold
copy, taken while nothing is using the store:

1. Close all clients that use the store, including MCP clients. Disable
   anything that could restart them. A client that reconnects can start
   the daemon again.
2. Note the PID that `graymatter daemon status` shows, run
   `graymatter daemon stop`, and wait until that process has exited.
   `daemon status` also says "not running" when it cannot connect, so it does
   not prove the store is closed.
3. Copy the data directory, leaving out the entries the table above marks
   "No". With 0.21.0 or earlier that means keeping `vectors/`. With 0.22.0
   `gray.db` and `MEMORY.md` are enough.
4. Start your clients again.

The Go library has `Store.Backup`, which writes a consistent image of
`gray.db` from a read transaction while the store is open. With 0.21.0 that
image leaves out `vectors/`, so restoring from it alone can lose semantic search.
From 0.22.0 the image is enough to restore both memory and semantic search.
I still recommend the cold copy for routine backups until I have tested
`Store.Backup` under concurrent writes.

## 2. What makes up a complete store

With 0.22.0, `gray.db` holds everything: the facts, their embeddings,
checkpoints, and the vectors the search index is built from. `MEMORY.md`
marks the directory as initialized; keep it with the rest.

With 0.21.0 and earlier, a complete store is `gray.db`, `MEMORY.md` and
`vectors/`, copied together from the same cold copy.

## 3. Restore

Restore into a new directory and keep the original until you have checked the
copy.

**With 0.22.0**, copy `gray.db` (and `MEMORY.md`) into an empty data
directory and start your clients. When the store opens with an embedding
provider, it builds the native index from the stored vectors. To check the restore, open it with the same release and look for a
known fact, a checkpoint if you use them, and something you would only find by
meaning. With the daemon running, `graymatter doctor --embeddings` reports
how many vectors its index holds and whether any namespace contains vectors
of different lengths. Without a daemon, the command inspects the stored facts.

Semantic search also needs an embedding provider that embeds your queries with
the same model that wrote the stored vectors. Facts whose vectors have another
length than your queries are still found by keywords and recency, and
`doctor --embeddings` names the namespaces that hold them. Vectors from
another model of the same length cannot be told apart, so restore with the
provider you wrote them with.

**With 0.21.0 or earlier**, restore `gray.db` and `vectors/` together, from
the same cold copy. A `gray.db` without its `vectors/` keeps every fact, but
recall can fall back to keyword and recency order without saying anything is
wrong.

**A 0.21.0 copy while 0.22.0 is installed.** Opening a data directory for
writing with 0.22.0 retires its `vectors/`. That is fine if you want to keep
using 0.22.0. If you want to run the copy with 0.21.0 instead, stop every
0.22.0 binary that could open it first (MCP servers, the daemon, hooks), and
restore it into a separate directory.

## 4. Moving to another machine

Moving a store is a restore on the other machine. With 0.22.0, `gray.db` and
`MEMORY.md` are enough; with 0.21.0 and earlier, copy the whole directory as
in step 3 of the backup. I have not yet tested a cold copy between Linux and
Windows. Keep the original until you have checked the copy on the destination.

## Upgrading, and going back

Opening an older store with a newer release is the normal upgrade path.
Before upgrading to 0.22.0:

1. Stop every binary that could start a daemon for that directory: MCP
   servers pinned to another version, Docker images, another installation.
2. Take a cold copy of the whole data directory, `vectors/` included. Going
   back to 0.21.0 needs it, because 0.22.0 retires `vectors/`.

The first writable open with an embedding provider in 0.22.0 copies the
stored vectors into a binary bucket in `gray.db`. On the Linux machine I
measured, that took about 9 seconds for 30,000 facts and 25 seconds for
100,000, and `gray.db` grew by about 4.2 KB per fact with 768-dimension
vectors. The store checks free space before migration and before each batch,
using the actual vector lengths for that batch. If space runs low, the store
keeps completed batches and reads the remaining vectors from the facts'
JSON, which is slower. A later writable open with an embedding provider can
resume the migration. While the daemon that tried the move is running,
`graymatter doctor --embeddings` reports it, with how much space it needs
and how much is free.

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

To go back, restore the copy you took before upgrading into a separate
directory and run it with its original release. Opening an upgraded store
in place with an older binary is an untested, unsupported rollback path.

## 5. Where to keep the store

Do not put the live store in git: `gray.db` is a binary file that changes all
the time. If the data directory is inside your checkout, `git clean -fdx`
can delete it, and a fresh clone will lack the untracked store. Keep a backup
outside the checkout. If the configured data directory is elsewhere, back up
that directory.

There is no lossless text format. `graymatter export --format json` is good
for reading your facts, but `graymatter import` recreates them as new facts,
without their IDs, timestamps, pins or relationships, so it is not a backup.
For full historical identity, the Go library's `Store.Backup` and
`RestoreLineageBackup` work on a complete database image.
