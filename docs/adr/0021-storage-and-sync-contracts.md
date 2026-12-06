# ADR 0021 — Storage mutation and synchronization contracts

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

- Require an observed revision for update, move, and delete. Require an expected-absent destination for create and restore. Verify a move's source and destination preconditions and permissions independently. Check current authorization and preconditions within the mutation's publication boundary. Return HTTP 409 for stale revisions on authorized requests. Subtree revisions follow [ADR 0011](0011-subtree-revisions.md).
- Append journal entries in the same transaction as metadata changes. Order entries by increasing committed sequence within a server. Bind opaque cursors to their authorization scope and invalidate them when it changes. Take a consistent snapshot at a fixed journal watermark and replay entries after that watermark. WebSocket hints only wake eligible jobs.
- Scope idempotency keys to the server, actor, device, and operation. Persist a canonical request digest and outcome with the mutation. Identical retries return the stored outcome subject to current authorization. Reject reuse with a different digest. Retention and expiry follow [ADR 0012](0012-sync-retention.md).
- Interpret paths relative to an authorized folder. Reject absolute paths, empty components, dot segments, NUL, and ambiguous separators. Resolve beneath an open root without traversing symbolic links. Apply mutations through anchored directories and verify containment at publication.

M2 defines operation-level storage and recovery transitions before implementation. M3 defines wire representations, errors, and pagination before integration.

## Verification

Verify denial after authorization changes, stale revision rejection, snapshot and replay without gaps, duplicate requests with matching and differing payloads, and containment during races involving paths and symbolic links.
