# ADR 0002: Bare Git and Object Storage Separation

- Status: Accepted
- Date: 2026-12-25

## Context

Git relies on a POSIX filesystem, `mmap`, and atomic `.lock` files; bare Git
repositories therefore cannot be stored in object storage. CAD binaries and
derived artifacts are large, immutable, and content-addressable. The Gitea
experience shows that keeping metadata history in Git and large blobs in object
storage avoids bloating repositories and enables direct transfers via presigned
URLs.

## Decision

- Store bare Git repositories on local disk under `<data-dir>/git/`.
  Authoritative revisions and branch refs live there.
- Store large binaries and artifacts in a content-addressed object store behind
  an `ObjectStorage` interface. Phase 1 provides a local filesystem adapter
  under `<data-dir>/objects/<aa>/<sha256>`; S3/MinIO support is added later
  behind the same interface.
- Treat stored objects as immutable: their bytes are addressed by SHA-256 and
  are never modified in place. Uploads are verified against the declared
  SHA-256 before acceptance.
- Expose presigned URLs (`ServeDirectURL`) for upload and download. In local
  mode these are short-lived HMAC-signed PDM routes; in S3 mode they are
  provider presigned URLs. PDM verifies authorization and repository state
  before issuing them.
- Never hardlink object-store content into a writable workspace. Writable
  files are independent copies; read-only content may be hardlinked or
  reflinked by the client. Object-store files themselves stay read-only.
- Orphan uploaded objects that never become referenced by a committed
  check-in are reclaimed by an orphan GC job.

## Consequences

- Git operations stay on local disk and keep POSIX atomic semantics.
- The Go server does not become the bulk data path for binary transfers.
- Local single-user deployments still work without S3 or MinIO.
