# ADR 0074: Short Waits After Repeated Wrong Passwords

- Status: Accepted
- Date: 2027-01-02

## Context

`Service.Login` recorded failed passwords but did not slow repeated guesses.
The general per-address `rate_limit_per_minute` is off by default and behind a
proxy counts every person at the proxy together. People who mistype a password
should continue after a short wait; sessions, API tokens and runners must not
be affected.

## Decision

### Counter and timing

The service keeps one in-memory sign-in throttle (`loginThrottle`) keyed per
account. An account is keyed by user ID when username or email resolves to a
user, so username, email and the password-change endpoint share one counter.
An unknown name is keyed by the typed text trimmed and lower-cased (bounded
length). Existing, unknown and deactivated names take the same code path and
return identical status, code, message and wait values (no hints).

- The first four counted failures return the normal `invalid_credentials`
  (login) / `wrong_password` (password change).
- The fifth counted failure starts a wait of 30 seconds and itself returns
  `429 too_many_sign_ins`.
- After a wait expires, each further counted failure doubles the wait:
  30 s, 60 s, 120 s, 240 s, then 300 s maximum.
- During a wait the password is not checked (not even a correct one), the wait
  does not grow, and no audit entry is added.
- A correct password (login or current password change) deletes the entry and
  starts from zero. Fifteen minutes without any attempt for an entry also
  resets it to zero.
- Counting happens before password verification. Concurrent requests reserve
  at most five counted attempts under the throttle lock; further concurrent
  requests see the active wait and return 429 without checking a password.
- `POST /api/v1/auth/password` uses the same counter for wrong current
  passwords and obeys an active wait before checking the current password.

### Answer and audit

`too_many_sign_ins` returns HTTP 429 with
`error.details.retry_after_seconds` (ceiling whole seconds, at least 1) and the
`Retry-After` header with the same integer. When a wait starts, one
`auth.login_paused` activity entry (group `users`, metadata `username` as in
`auth.login_failed`, plus `userId` when known) is recorded. Blocked attempts
during the wait add no activity entries.

### Memory, restart and unaffected surfaces

The counter lives only in process memory and is bounded to a fixed maximum of
4096 entries. At capacity, idle-expired entries are pruned first; otherwise the
oldest unknown-name (`name:`) entry is evicted first and an account (`user:`)
entry only when no unknown-name entries remain (oldest `lastAttempt`, with a
deterministic key tie-break). A restart clears the counter. Signed-in sessions,
API tokens and runner credentials do not consult it.

## Known limits

- Someone who knows a username can keep that person waiting up to five minutes
  before a new sign-in. The wait is deliberately short and existing sessions
  continue.
- It does not prevent trying one password across many names; doing that needs
  the real client address behind a proxy and is out of scope.
- Memory resets on restart and is per process (one PDM server process per data
  directory).

## Related

- [User Management](../development/user-management.md)
- [Production Operations Runbook](../development/production-operations-runbook.md)
