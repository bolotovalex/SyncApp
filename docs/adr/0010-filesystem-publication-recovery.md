# ADR 0010 — Recover file publication from durable operation records

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Persist a prepared-operation record before publishing file changes. Record the affected paths, expected old and new content identities, and references to staged and retained bytes. Preserve the prior indexed content under [ADR 0009](0009-external-change-retention.md).

On restart, reconcile each prepared operation before exposing its affected paths as consistent. If the observed state matches the old or the intended new state, use the operation record to complete or abort safely. If an external change makes the result ambiguous, preserve the available bytes and block mutations on the affected paths until reconciled. Unrelated paths remain available.

Commit metadata, journal entries, and any idempotency outcome together. Return success only after durable filesystem publication and metadata commit. M2 must define the exact transitions for each operation, including partial cross-filesystem moves and idempotent recovery.

## Verification

Inject failures before publication, after filesystem publication and before SQLite commit, and after SQLite commit. Restart and verify the resulting bytes and journal, including after a second restart. Exercise an external change in the recovery window, a partial cross-filesystem move, and a failure while preserving prior bytes.
