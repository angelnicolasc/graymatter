# 018 — The native vector index is built in memory from gray.db

**Status:** Accepted · **Date:** 2026-12-09

## Context

Up to 0.21.0 the native vector index was a chromem-go collection persisted in
`vectors/`, beside `gray.db`. It was derived data: every vector in it was also
stored on its fact in `gray.db`. A missing `vectors/` did not trigger a full
rebuild. In 0.20.1 a change of embedding provider triggered re-indexing. In
0.21.0 a writable open could repair missing vectors in namespaces with a
revision history.

[#152] showed what that costs. A `gray.db` restored on its own, which is what
`Store.Backup`, `RestoreLineageBackup` and the 0.21.0 upgrade notes produced,
kept every fact. In the reproduced 0.21.0 restore the index opened empty,
recall fell back to keyword and recency ranking, and no response said so.
Copying only `gray.db` to a new machine carried the same risk.

Within a namespace, chromem-go named each document file using the first four
bytes of the SHA-256 hash of its fact ID. Two distinct IDs could share a
filename. After reopening, the index could return only the last document
written to that file. The in-memory index keys documents by their full IDs.

The persisted index needed a quarantine and recovery path
(`vector_recovery.go`) that could not repair every restore.

## Decision

The native index lives only in memory. With an embedding provider, even
a read-only open builds the index from the vectors in `gray.db`. A
keyword-only open skips both migration and index construction.

- **A binary copy of each vector.** Decoding every fact's JSON took about
  97 % of the build. Each eligible fact's vector is also stored as raw
  little-endian float32 in a `vector_bin` bucket, with a per-fact mark
  (CRC-32C and length of the fact row) in `vector_mark`. One write path keeps
  both in the same transaction as the fact. A mark that does not match its row
  means some writer bypassed that path, and the build reads that fact's JSON
  instead. The first writable open with an embedding provider migrates
  existing stores in resumable batches. Each batch checks available disk
  space using the actual lengths of its vectors. If the space is short or
  a batch fails, the store still opens and builds from JSON.
- **Groups by real vector length.** The index keeps one collection per
  namespace and vector length. It does not trust the dimension recorded in
  `meta`. A query compares only the group of its own length, and the recall
  says `vector_index_incomplete` when other groups exist.
- **Documents hold only ID and vector.** A fact that stops being eligible
  (retired, turned into an alias, deleted) leaves the index when its
  transaction commits.
- **The old index is retired.** A writable open renames `vectors/` and old
  quarantines to `vectors.trash-*` and deletes them in the background. It never
  follows links.
- **Degradation is said everywhere.** `vector_fallback` gains
  `embedding_provider_unavailable` and `vector_index_incomplete`, with a fixed
  precedence when recalls are combined. MCP batch search, the hooks, CLI recall
  and `doctor --embeddings` carry it. A daemon advertises
  `native-vector-index-in-memory-v1`; a newer client warns when the daemon
  lacks it.

## Consequences

- Restoring `gray.db` alone restores semantic search, through every route
  that produces it.
- Opening with an embedding provider incurs the build cost. On the machine I
  measured, at 30,000 facts of 768 dimensions, opening took 3.1 s on Linux
  and 2.1 s on Windows, of which the build was 0.6 s and 0.3 s. The old
  index opened in 5.8 s and 3.4 s. Peak anonymous memory was lower than with
  the persisted index (186 MiB against 214 MiB on Linux).
- The first writable open with an embedding provider after upgrading also
  migrates existing vectors. At 30,000 facts the median migration time was
  8.87 s on Linux and 7.84 s on Windows. The longest runs took 10.06 s and
  8.27 s, respectively. `gray.db` grows by about 4.2 KB per fact at 768
  dimensions.
- A read-only open with an embedding provider incurs the index build cost
  but skips migration.
- `vectors/` is gone after the first writable open. Going back to 0.21.0 needs
  the copy taken before upgrading, restored into a separate directory.
- A custom `VectorBackend` is unaffected: it keeps its own persistence.

## Alternatives rejected

- **Rebuild `vectors/` on open when it is missing or stale.** This keeps a
  second copy of every vector on disk. The store would still need to detect
  a stale index and quarantine it.
- **Build from JSON only, without the binary bucket.** It is simpler, but
  decoding the JSON made opening slower than with the persisted index (9.7 s at
  30,000 facts on Linux).
- **Add `vectors/` to `Store.Backup`.** That fixes one route and leaves
  copies of `gray.db`, synced folders and the old upgrade notes broken.
- **Trust the dimension in `meta`.** Stores written with a non-default model
  record a dimension that their vectors do not have. Grouping by real length
  covers them without a migration.

## Reversal condition

Revisit if building the index at open exceeds 10 s for a 100,000-fact store on
the CI Linux runner, or if peak memory at open exceeds that of a persisted
index on the same store. The answer then is a persisted cache that is
rebuilt from `gray.db` whenever it does not match it, never one that is
the only copy.

[#152]: https://github.com/angelnicolasc/graymatter/issues/152
