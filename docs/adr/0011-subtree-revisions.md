# ADR 0011 — Subtree revisions for recursive mutations

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Each folder has an opaque subtree revision. A committed mutation of the folder or any descendant changes the folder's subtree revision. Update the revisions of affected ancestor folders atomically with the mutation, including ancestors of both source and destination for a move.

Recursive deletion and folder moves require the observed source subtree revision. The server checks authorization and revision preconditions before publication. If the authorized request supplies a stale revision, return HTTP 409 and leave the subtree unchanged.

## Verification

Race a descendant update against recursive deletion and against a folder move. Verify that after the descendant update commits, the stale recursive request returns HTTP 409 and preserves the latest content. Verify that a successful move updates the affected source and destination ancestors.
