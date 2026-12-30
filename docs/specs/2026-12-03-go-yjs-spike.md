# Go Yjs spike (P0, contract C6)

Date: 2026-12-03. Phase P0 of [`2026-12-03-go-backend.md`](2026-12-03-go-backend.md).

## Decision

The Go server uses **`github.com/Deln0r/ygo` v1.61.0**, pinned exactly, with one addition: a public
way to write and read a typed (non-string) XML attribute. v1.61.0 has `XmlElement.SetAttribute(name,
value string)` only. BlockNote stores numbers, booleans, `undefined` and arrays as attributes
(`level`, `checked`, `start`, `colwidth`), and `write_blocks`, `reconcile_blocks` and `sanitize`
write them. The fix is a 3-line method that calls the internal `Map.Set`; a patched copy passes
the check below (113/113). Ask upstream for `XmlElement.SetAttributeAny` / `GetAttributeAny`. Until
it is released, use a `replace` to a fork with that method. Done in W1d: the fork is
`server/third_party/ygo` (v1.61.0 plus `GetAttributeAny` / `SetAttributeAny`). Upstream released them in
v1.64.0 ([#208](https://github.com/coollabsio/orbit/issues/208)); the fork is gone.

`reearth/ygo` v1.57.2 is rejected: it decodes both `undefined` and `null` to Go `nil` and writes
`null` back. That changes 103 of 113 real documents when the server re-encodes them (for example
`numberedListItem.start: undefined` becomes `null`, which the BlockNote walk reads as a `start: null`
prop). Its full-state encoding is also larger than yrs's: median 1.62x, maximum 8.61x.

No fallback (yrs through cgo/yffi, or a Rust sidecar) is needed.

## Corpus

- Real document states, read-only: 113 snapshots (`page_collab_docs.snapshot`,
  `task_collab_docs.snapshot`). Postgres `orbit_dev`: 38 pages and 5 tasks. SQLite: 66 pages from the
  main dev database, 4 from the `database-rows-at-scale` worktree. Largest: 52 KB. The worktree has no
  `data/` database.
- Update logs: no database has rows in `page_collab_updates` or `task_collab_updates` (compaction
  folds them into the snapshot). So the logs are generated: 3 browser-library clients (`yjs`
  13.6.33 from the repo) edit on top of each real snapshot, with periodic sync. Edits: typing
  (accented letters, CJK, emoji, ZWJ sequences, newlines), deletes, marks (`bold`, `italic`, `link`,
  `textColor`), new blocks with typed attributes, block deletes, attribute changes. Total: 27,053
  updates; 6 large docs have 2,000 updates each, the others 150. Each log also exists in a shuffled
  order (pairs swapped, then reversed) for out-of-order delivery.

## Results

Reference: yrs 0.28.0 (the server's version), plus JS `yjs` 13.6.33 where yrs and JS disagree. Each
row counts docs (out of 113). "Same document" means equal state vector, equal `prosemirror` tree,
nothing pending, and each side's full state applied to the other changes nothing.

| Check | Deln0r/ygo 1.61.0 | reearth/ygo 1.57.2 |
|---|---|---|
| Replay snapshot + log, nothing pending | 113 | 113 |
| State vector equals yrs | 113 | 113 |
| `prosemirror` tree equals yrs (typed attrs, text runs, marks) | 112 (1)  | 10 (2) |
| Full v1 state, applied in yrs: same document | 112 (1) | 10 (2) |
| Full v1 state byte-identical to JS yjs after the same replay | 113 | 0 |
| Diff from the snapshot's state vector, applied in yrs: same document | 112 (1) | 10 (2) |
| Diff from the mid-log state vector, applied in yrs: same document | 112 (1) | 15 (2) |
| Merged batches of 20 updates, replayed in yrs: same document | 113 | 10 (2) |
| Shuffled delivery converges to the JS tree | 112 (3) | 10 (2) |
| y-sync: decodes yrs frames (step 1, step 2, update, awareness, query) | 113 | 113 |
| y-sync: encodes byte-identical frames from the same payloads | 113 | 113 |
| y-sync: yrs decodes its step 1 / step 2 / update frames | 112 (1) | 10 (2) |
| Awareness update: apply and re-encode, byte-identical | 113 | 0 (4) |
| Awareness update: apply and re-encode, same JSON | 113 | 113 |
| Server edit (insert block, replace text, set attribute) applies in yrs, same tree | 112 (1) | 10 (2) |
| Server edit writes typed attributes (`level: 2`, `isToggleable: false`) | 0 (5) | 113 |
| Same, with the 3-line `SetAttributeAny` patch (adds `undefined` and `[120, 80.5]`) | 113 | n/a |

1. One doc has a concurrent formatting race where yrs and JS yjs disagree (`underline` present in
   yrs, absent in JS). Deln0r and reearth both give the JS result, the one the browsers have.
2. Every failure is the `undefined` attribute read and written as `null`. With `undefined` and
   `null` treated as equal, reearth's tree equals yrs's on 112/113 docs, and the remaining one is
   note 1.
3. JS yjs itself gives a different tree for the shuffled order on the note-1 doc.
4. reearth parses the awareness JSON into a map and marshals it again, so key order changes.
5. A string `"2"` is written. yrs and the BlockNote walk read it as a string.

The BlockNote JSON is compared through the tree dump: the Rust walk (`fragment_to_blocks`) reads
only the tags, the typed attribute values, child order and the `diff` chunks of each XML text with
their marks. Equal dumps give equal BlockNote JSON. The Go port of the walk itself belongs to P3.

## Findings about yrs 0.28.0 (the current server)

- With the shuffled (mostly reversed) delivery, yrs keeps updates pending forever in 98/113 docs;
  JS yjs and Deln0r integrate all of them. The hub applies client updates in arrival order, so this
  matters only when updates arrive out of order (another server's relay, reconnects).
- yrs's full-state bytes never equal JS's (113/113 differ) but decode to the same documents.

## What the Go hub still needs to write

- The y-websocket envelope is in `Deln0r/ygo/protocol` (`EncodeSyncMessage`, `EncodeAwareness`,
  `Read`). The hub's own rules (rate limits, size limits, user rewrite in awareness) stay ours.
- `update_too_deep` is ported (`doc.UpdateTooDeep`, W1d).
  `missing_bytes` needs the size of the pending update: v1.61.0 has `HasPending` and `MissingSV`
  but no public pending-update bytes. Track the bytes of updates that left something pending, or
  ask upstream for an accessor.
- Typed attribute reads use the fork's `XmlElement.GetAttributeAny`.

## Not done

- No live co-editing test with browsers: the Go collab hub does not exist yet. The generated logs
  come from the browsers' own library, which is the closest offline check.
- No performance comparison. Both Go libraries replayed all 113 docs 3 times in about 1 s each.
  This is not a benchmark.

## Reproduce

Throwaway tools in `/tmp/yjs-spike` (not in the repo): `gen.mjs` (update logs), `ref/` (Cargo
project, yrs =0.28.0 only: reference artifacts and the yrs-side checks), `jsref.mjs` and
`jsreplay.mjs` (JS oracle), `patchtest/` (patched Deln0r), `summarize.py`, `run.sh` (all steps). Go
harness: `server/internal/spike/yjs/`, deleted in W1d with `reearth/ygo`; the collab core's parity
is pinned by the golden tests in `server/internal/collab/doc/testdata/golden`.
The snapshots were dumped with `SELECT encode(snapshot, 'hex')` and SQLite opened with
`mode=ro&immutable=1`.
