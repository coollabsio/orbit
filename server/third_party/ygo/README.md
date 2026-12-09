# ygo (Orbit fork)

A copy of [`github.com/Deln0r/ygo`](https://github.com/Deln0r/ygo) **v1.61.0** (MIT, see
`LICENSE`), used through a `replace` directive in the root `go.mod`. Why this library:
[`docs/specs/2026-12-03-go-yjs-spike.md`](../../../docs/specs/2026-12-03-go-yjs-spike.md).

## Patch

`internal/types/xml.go`: `XmlElement.GetAttributeAny` and `XmlElement.SetAttributeAny` read and
write a typed attribute (number, boolean, `undefined`, array). BlockNote stores `level`, `checked`,
`start` and `colwidth` this way; v1.61.0 reads and writes string attributes only.

`internal/doc/doc.go`: a random client id has 53 bits, as yrs 0.28 `ClientID::random` gives; v1.61.0 gives 32
bits. Nothing else changed.

## Removed from the copy

Tests, `testdata`, docs, examples, benchmarks, `cmd`, `tools`, and the packages Orbit does not use
(`server`, `client`, `persist`, `attribution`). The `go.mod` drops their dependency
(`github.com/coder/websocket`).

## Updating

Copy the new release's library packages the same way, apply the patch again, and run
`go test ./server/internal/collab/...`. Drop the fork when upstream has typed attribute accessors.
