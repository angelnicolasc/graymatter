# Backup and restore

Run `graymatter doctor --embeddings` to check the provider, model, and
coverage before you [change providers](#changing-the-embedding-provider)
or move the store. Run `graymatter --version` before making a backup.
The files you need depend on which version will open the copy.

- **0.22.0 and later** keep facts, checkpoints, and embeddings in `gray.db`. Keep
  `MEMORY.md` with it. When you open the copy with the same embedding
  model, GrayMatter rebuilds the native search index in memory.
- **0.21.0 and earlier** also need the matching `vectors/` directory.
  Without it, you can still find facts by keyword but miss them when
  searching by meaning ([#152](https://github.com/angelnicolasc/graymatter/issues/152)).

Before upgrading, [make a cold backup](#1-routine-backups) and keep it
in a separate directory. Include `vectors/` if you are upgrading from
0.21.0 or earlier. From 0.22.0, the first writable open removes that
index. Keep the original backup if you might need to
[go back to 0.22.0](#going-back-to-0220) or [0.21.0](#going-back-to-0210).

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
| `config.salt` | Random bytes used to compare API keys and private Ollama endpoints within this store | No. The daemon can generate a new salt after a restore. |
| `daemon.log` | A log | Optional |
| `graymatter.addr`, `graymatter.pid`, `graymatter.sock` | Belong to the running daemon | No, and never restore them |
| `vectors/` | The search index of 0.21.0 and earlier | Yes up to 0.21.0. No from 0.22.0 |
| `vectors.quarantine-*`, `vectors.trash-*` | Old search indexes set aside, waiting to be deleted | No |

From 0.22.0 nothing reads `vectors/`. The first writable open renames it to
`vectors.trash-*` and deletes it in the background. Exclude `vectors/`,
`vectors.quarantine-*` and `vectors.trash-*` from backups made with
0.22.0 or later.

The daemon creates `config.salt` at startup if it's missing. The file holds
32 random bytes. On Unix, only its owner can read or write it. On Windows,
it inherits the directory's permissions. If you lose the file while the
daemon is running, a client that needs to compare keys or a private
Ollama endpoint can recreate it. Read-only diagnostics report which
comparisons are unavailable and leave a missing salt alone.

Creating the file requires hard links. If creation fails or the file is
invalid or unreadable, clients skip key comparisons. If you explicitly
selected an Ollama URL with credentials, a query, or a fragment, the
client must verify it before sending text to an active Ollama provider.
Check the directory permissions if that comparison fails. Other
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
`gray.db` from a read transaction while the store is open. From 0.22.0 that
image includes what you need for semantic search. In 0.21.0 it leaves out
`vectors/`. Prefer a cold copy for routine backups, especially if other
processes write to the store.

## 2. What makes up a complete store

From 0.22.0, `gray.db` contains the data you need for both keyword and
semantic search. You can use keyword search without an embedding provider.
For 0.21.0 and earlier, restore `gray.db` and `vectors/` from the same
backup. Mixing copies can leave search results out of date.

Keep `MEMORY.md` and `kg.auto` if present. They preserve initialization
and automatic graph settings when you restore the directory.

## 3. Restore

Restore into an empty directory. Keep the original until you've checked
the copy.

1. Copy the files for the version you plan to run. If you're rolling back,
   follow the steps for [0.22.0](#going-back-to-0220) or
   [0.21.0](#going-back-to-0210) before starting any clients.
2. Check the provider, model, endpoint, and credentials in the environment
   that will open the store. Use the original provider and model. On
   0.22.0 and earlier, automatic selection tries a reachable Ollama first,
   then OpenAI or Voyage with a key. Moving the store can change that
   selection. Check the [current selection rules](#changing-the-embedding-provider)
   before opening a copy with a newer version.
3. Run `graymatter --dir /path/to/store doctor --embeddings` on the copy.
   Without a daemon, this inspects the stored facts. Start the same
   release with the restored directory and original model. Run the check
   again to see the active provider and index coverage.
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

A query can only match vectors of the same length. Different models can
produce vectors of the same length. A positive rank confirms that a
vector matched, but it cannot confirm that you chose the original model.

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

Make a [cold backup](#1-routine-backups) before upgrading. Keep the
original backup untouched. Check that MCP servers, hooks, and containers
all use the version you intend to run.

If you are upgrading from 0.21.0 or earlier, the first writable open
with an embedding provider saves a compact copy of each vector in
`gray.db`. This can slow down the first open. With 768-dimensional
vectors, the database can grow by about 4.2 KB per fact. Migration needs
additional free space, especially on Windows.

If free space runs low, GrayMatter keeps completed batches and reads the
remaining vectors from the facts, which takes longer. Run
`graymatter doctor --embeddings` while the daemon is running to see the
space needed and the space available. Free up space and reopen the store
for writing with an embedding provider to resume.

### Changing the embedding provider

Run `graymatter doctor --embeddings` first. If you use a custom data
directory, add `--dir /path/to/store` to each command. Check the provider
and model before you switch. The change affects everyone using the store.
The selected service may receive existing facts and new queries and may
charge for embedding them. A large conversion can take minutes or longer
before the daemon starts accepting requests.

In automatic mode, a store with live embeddings keeps its provider family.
If the provider is unavailable, you can still search by keyword and recency.
If the store uses Ollama and the server is down at startup, GrayMatter
checks again in the background at most once every 30 seconds. OpenAI and
Voyage keys are read at startup.

Without live embeddings or a switch in progress, automatic mode tries
Ollama, then OpenAI with a key, then Voyage with a key, then keyword
search. If OpenAI or Voyage supplies the first stored embedding while
Ollama is down, the store keeps using that provider when Ollama returns.
The report shows `fallback` as the family origin. To use Ollama instead,
select it explicitly. If no provider was available at startup, automatic
mode keeps checking for Ollama in the background.

1. Close all clients. Stop any service that can restart the daemon.
   Run `graymatter --dir /path/to/store daemon stop` and wait for it to
   exit. Make a [cold backup](#1-routine-backups) before switching.
2. Choose `ollama`, `openai`, or `voyage`. Install the selected Ollama
   model, or supply `OPENAI_API_KEY` or `VOYAGE_API_KEY` for the selected
   cloud provider. Check the endpoint. Set `GRAYMATTER_EMBEDDING` in the
   environment that starts the daemon. For systemd, use `Environment=`
   or `EnvironmentFile=` in the unit. For launchd, use
   `EnvironmentVariables` in the service's plist.
3. Start the service with that setting or open the store from your shell.
   For example, this command selects Ollama in a POSIX shell. Replace the
   directory and project ID with yours.

   ```sh
   GRAYMATTER_EMBEDDING=ollama graymatter --dir /path/to/store recall my-project "project goals"
   ```

   Before converting existing embeddings, GrayMatter checks the new
   provider with a single request using fixed text. A failed check leaves
   the previous selection in place. If Ollama lacks the model, run
   `ollama pull` with the model name and try again.
4. Run `graymatter --dir /path/to/store doctor --embeddings` again.
   Once the switch finishes, you can remove the setting for subsequent
   starts. Keep the model, endpoint, and credentials available. Automatic
   selection follows the saved family. To keep vector search off instead,
   leave `GRAYMATTER_EMBEDDING=keyword` set across restarts.

When connecting to a daemon, an explicit `auto` requires it to confirm that mode.
Leaving the variable unset or blank lets a client accept the running daemon's mode.
See [Sharing a daemon across projects](integrations.md#sharing-a-daemon-across-projects).

### Reading the embedding report

Run `graymatter doctor --embeddings --json` to see the available fields.
Without a running daemon the report can describe stored data but cannot
confirm which provider will answer a query.

| Field | How to read it |
|---|---|
| `provider_family`, `family_origin` | The family and how it was chosen. `default` indicates the first automatic choice, `explicit` a deliberate choice, `store` a recorded family, and `historical` a hint from older metadata. `fallback` identifies a cloud provider selected when Ollama was unavailable. |
| `guard_state` | `adopted` means GrayMatter selected a provider. `keyword` means keyword search. `offline` means the report used stored data. For `not_configured` check the key, and for `unreachable` check the service. For `unknown_family` or `dimension_mismatch`, verify the original provider and select the intended provider explicitly. |
| `registered_model`, `active_model` | If the model changes within the same family and declared dimension, `vector_model_mismatch` warns you. Compatible vectors stay in use. Writing a new fact leaves the notice in place. Returning to the recorded model clears it. |
| `unembedded_facts`, `unembedded_by_namespace` | Eligible live facts without an embedding. They can still match by keyword. Restoring service alone does not fill these gaps. |
| `keyword_writes` | Lifetime count of writes made in automatic mode when the store had no required family and no available provider. Writes that failed to get an embedding count separately in `degraded_facts`. |

A successful Ollama availability check only confirms that the service
responded. A query can still fail if the model is missing. Check that the
model named by `GRAYMATTER_OLLAMA_MODEL` is installed.

On standard older stores, the recorded startup dimension can suggest a family.
The hints are 768 for Ollama, 1536 for OpenAI, and 1024 for Voyage. A
custom model or provider may produce the same lengths. Confirm the
original settings before using a store of uncertain origin. When you
switch, GrayMatter regenerates vectors of unknown origin even when
their lengths match the destination.

### While the store is opening

Use `graymatter status`, `graymatter daemon status` or
`graymatter doctor --embeddings` to check progress. While the store is
opening, the CLI can print a notice on standard error. A conversion
count appears once GrayMatter has finished checking the facts. A
command waiting for the daemon can be interrupted without stopping the
daemon. With `--no-daemon`, interrupting the command also stops the work.

During optimization, `graymatter daemon stop` waits for the daemon to
start listening and then requests shutdown. During a change of embedding
provider, it requests cancellation. Before the change takes effect the
previous provider stays in place. After that point, a call in progress
can finish and the remaining work pauses. To resume, run a command such
as `graymatter recall my-project "project goals"` in the same data directory.
GrayMatter keeps the destination and the work already committed. You
can resume without setting the variable again. Restore access to the
destination first if the provider is unavailable. Inspection, automatic
reconnections, and background hook processes preserve the pause.
An initial MCP or hook connection can start a new switch if it explicitly
selects a different provider family. Changing only the model leaves the
pause in place. To keep a managed daemon paused, stop the service and
disable automatic restarts.

If the pause identifies a previous provider, select that family explicitly
to return to it. GrayMatter reuses compatible vectors with a confirmed
origin and converts the remaining facts, including those with no vector.
This can send text to the previous service again.

MCP can initialize while the store opens. Memory tools wait for the
store. During a long migration or re-embedding, a session hook may skip
context. If a hook reports that it could not save a fact, send it again
after the store opens. Hooks do not queue those writes.

### Going back to 0.22.0

Close the clients, disable hooks and services that can restart the daemon,
and run `graymatter daemon stop`. Keep the newer store intact. Restore
the backup made before upgrading in a **separate directory** and point
0.22.0 and its clients at that copy. It lacks any writes made after the
backup. Never open a partially converted store with an older binary.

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
