# ADR 0014 — Client conflict resolution in Stage 1

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

The default client policy is to keep both versions. Preserve the conflicting content under a separate name without overwriting an occupied path. Users can explicitly choose the local or server version. If automatic resolution cannot safely preserve both versions, leave the conflict pending for manual resolution. Continue synchronizing unrelated files.

The server checks revision preconditions and returns HTTP 409 for stale mutations. The client owns conflict resolution. Applying a resolution requires current preconditions. If another edit occurs before publication, re-evaluate the conflict.

M4 must define conflict copy naming and recovery, including retries, case collisions, and concurrent delete and edit.

## Verification

Verify that two concurrent edits preserve both versions by default, both explicit choices apply with current preconditions, and a pending conflict leaves unrelated files eligible for synchronization.
