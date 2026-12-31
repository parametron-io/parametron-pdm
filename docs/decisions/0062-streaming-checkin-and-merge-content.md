# ADR 0062: Streaming Check-in and Merge Content

- Status: Accepted
- Date: 2026-12-31

## Context

`CheckinRepository` read every changed object fully into memory and held all
contents until `gitstore.BuildCommit` wrote the tree; a merge did the same via
`contentForState`. A single 300 MiB check-in raised the server RSS from 27 MiB
to 644 MiB, and a 1 GiB file did the same on a real server. Clients upload
directly to S3 in S3 mode, so the server must still read the full content to
verify its SHA-256 during check-in; it must not stop at the first zero byte of a
binary file.

## Decision

- **Stream every object once, one after the other.** `gitstore.ClassifyContentStream`
  computes binary/text (`isBinaryContent` rule unchanged: any zero byte or
  invalid UTF-8 anywhere), exact byte size, and SHA-256 while reading the
  stream to EOF. The UTF-8 detector carries incomplete multi-byte sequences
  across read boundaries and checks trailing bytes at EOF, so a chunk split
  inside a rune, a zero byte only at the end, or invalid UTF-8 only at the end
  classify exactly like the old whole-content check.
- **Binary content never enters memory or Git raw.** For binary objects the
  check-in/merge classifies the stream, verifies the digest against the
  content-addressed object name, and gives Git the same small LFS-style pointer
  (`StoredBlobPointer`). Text objects are streamed again through
  `git hash-object -w --stdin` via `CommitChange.Open`; that Git-streaming read
  also hashes the bytes and returns `ErrContentDigestMismatch` if they no
  longer match `change.SHA256`, so a changed object between classification and
  the Git write refuses check-in with `storage_failed` / "read object content
  failed" and merge with `storage_failed` / "read merge content failed" without
  moving a branch or leaving quota reserved. They are never loaded into a
  `[]byte` or held across files. Empty files remain raw empty blobs.
  `gitstore.ListTreeFiles` also streams `git cat-file blob` output instead of
  buffering each tree blob.
- **S3 SHA-256 check stays mandatory and full-stream.** `classifyObject` opens
  the object, streams all bytes to EOF, and compares the computed SHA-256 with
  the expected object digest. A wrong S3 object (including one that starts with
  a zero byte) fails check-in with the existing `storage_failed` /
  "read object content failed" error, fails the check-in intent and releases
  quota/reservations without moving the branch. Local objects get the same
  verification.
- **Merge only loads full text for the three-way text merge.** Binary/conflict
  inspection and applied binary states stream with classification; full
  `contentForState` reads happen only when base, target, and source are all
  text and a real three-way `git merge-file` runs. Text branches are then
  streamed into the merge commit; unconflicted binary copies use pointers.
- The text/binary rule, Git blobs, deterministic commit contents, API answers,
  error codes, quota, idempotency, and direct client-to-S3 transfer (ADR 0002,
  ADR 0026) are unchanged. Config repository and record-package reading and
  size limits (#134, #137) remain out of scope.

## Verification

- `internal/pdm/gitstore/stream_test.go`: chunked UTF-8/zero/invalid/empty
  classification matches `isBinaryContent`; streamed and in-memory commits
  produce identical commit/tree/blob bytes (old-way comparison).
- `internal/pdm/service/workspace_stream_test.go`: check-in edge cases
  (UTF-8 split between reads, zero only at end, invalid UTF-8 only at end,
  empty, 8 MiB text) compare every Git blob with the old-way blob; corrupt S3
  object with an early zero byte fails without moving the branch; opt-in
  `PARAMETRON_LARGE_PDM_TEST=1` 512 MiB binary check-in and merge keep Go heap
  growth under 64 MiB.
- Real-server measurement with local storage and a 1 GiB binary file
  (VmRSS sampled every 5 ms; before `506c2d1`, after this change):

  | Operation | Before peak RSS (growth) | After peak RSS (growth) |
  | --- | --- | --- |
  | Check-in | 2,171,220 KiB (+2,141,876 KiB) | 29,708 KiB (+176 KiB) |
  | Merge | 2,213,048 KiB (+2,188,068 KiB) | 28,040 KiB (+5,308 KiB) |

  The merge baseline starts near 23-25 MiB after server restart; the small
  merge-growth difference is Go heap/merge metadata, not file-sized.
