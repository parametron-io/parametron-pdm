# ADR 0048: Optional Check-In Commit Message and Request-Hash Contract

- Status: Accepted
- Date: 2026-12-28

## Context

Check-in callers need an optional human-readable commit message while keeping
message-less clients/retries compatible and preserving the `Parametron-Intent`
trailer that recovery scans for.

## Decision

- `CheckinInput`/`CheckinRequest` accepts optional `message`. Empty or
  whitespace-only messages are treated as omitted: legacy generated
  `checkin: <key>` message and the exact legacy request hash are preserved.
- A supplied non-empty message is normalized: CRLF becomes LF, input must be
  valid UTF-8, NUL/control characters other than LF are rejected, length is
  bounded to 4096 Unicode code points, and any line whose trimmed
  case-insensitive form starts with `Parametron-Intent:` is rejected with
  `400 invalid_message` (details reason). Validation runs before locks,
  quota reservations, intents, refs, or commits are touched.
- Non-empty normalized messages are included in `request_hash` (`message`
  omitted from canonical JSON when empty, keeping message-less hashes
  byte-identical), and become the commit message via `BuildCommit`; the
  `Parametron-Intent: <key>` line is always appended as the final commit line
  so `FindCommitByIntent` and recovery work for message-bearing commits.
- Commit history responses already expose commit messages and now show the
  supplied message; identical key/message retries are idempotent while changed
  messages with the same key return `request_hash_mismatch`.

## Consequences

- Studio/API clients can provide meaningful commit messages safely without
  breaking legacy clients or recovery.
