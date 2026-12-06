# ADR 0015 — Version history retention defaults

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

By default, keep previous versions for up to 30 days and retain at most 20 previous versions per file. Apply both limits. The server administrator can configure the maximum age and count.

The version history policy is independent of trash retention and of the copy backing the currently indexed revision under [ADR 0009](0009-external-change-retention.md). Cleanup preserves content still referenced by live revisions, trash, or prepared operations.

## Verification

Verify that version cleanup applies each limit independently and both together. Verify that cleanup preserves other references and that remaining history can be restored.
