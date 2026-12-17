# 019 — Bind automatic embedding selection to the store's provider family

**Status:** Accepted · **Date:** 2026-12-16
**Amends:** [005](005-embedding-degradation-chain.md)

## Context

A laptop can open the same store with Ollama running one day and stopped
the next. An editor may have a cloud API key that the terminal lacks.
Choosing the first available provider on every open can send stored text
to a new service and incur charges without an explicit request.

Two providers can also return vectors of the same length. For example,
Ollama with `mxbai-embed-large` and Voyage with `voyage-3` can both return
1024 values. Matching lengths do not establish that the vectors share a
coordinate system.

## Decision

Automatic selection waits for the store's identity. A store with live
embeddings uses its recorded family. Older stores may have only a recorded
dimension. For standard stores that dimension can guide provider selection.
A historical hint never establishes the origin of an individual vector.
When the family is unknown or the expected provider is unavailable or
declares a different dimension, recall uses keywords and recency.

For a store without live embeddings or a committed conversion, try Ollama,
OpenAI, Voyage, then keyword search. Record a cloud fallback with the
first stored embedding. Retry Ollama in the background only if the store
can adopt it and has no active provider. A successful retry follows the
same rules as opening with Ollama available. For an unbound store, save
only the declared dimension before allowing requests. Preserve a historical
dimension hint. Record the family and its origin with the first successful
embedding write. A read-only open makes the choice in memory. An outage
never initiates a conversion.

An explicit switch checks the destination with one fixed request before
storing the target family, its startup dimension, and the conversion queue
in one transaction. A request can produce a different vector length.
Use the actual length for search. Track the provider family of each newly
generated vector alongside the vector. A conversion commits the vector,
its origin, and completion of that fact's work together.

Once the queue is committed, an interruption preserves the destination
even before the first vector commit. If only conversion work is pending,
vector ranking can use confirmed destination vectors that match the
query length. An ordinary
pending revision still blocks vector search in its namespace. A return
to an earlier family reuses only compatible vectors of known origin.

## Consequences

- When using a daemon, setting `GRAYMATTER_EMBEDDING` explicitly requires
  confirmation of the mode, even for `auto`. Explicit `keyword` applies
  only while set.
- A first successful cloud fallback continues to serve the store even
  when a local provider comes back. The embedding report identifies it.
- A different model in the same family with the same declared dimension
  produces a warning. A single new write cannot establish that all
  existing vectors use the new model.
- Facts saved without vectors remain searchable by keyword. Recovery
  alone does not fill the gaps in vector coverage.
- A conversion can delay startup and incur provider charges. The operator
  can inspect progress, pause the work, and resume it later. See
  [Changing the embedding provider](../backup-and-restore.md#changing-the-embedding-provider).

## Alternatives considered

Selecting by length alone would mix unrelated vectors. Retrying the full
provider list on every open would allow an outage to change where stored
text goes. Rebuilding every vector after any model name change would
charge for work the operator had never requested, including equivalent
Ollama names with and without `:latest`.

## Reversal condition

Revisit the historical dimension hints when supported upgrades can
determine the origin of every live vector without them. Revisit the
model warning when a store can identify every vector's model and a
resumable conversion can replace only the incompatible vectors with the
operator's consent.
