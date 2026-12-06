# ADR 0009 — Retain indexed content for external-change recovery

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Before publishing an indexed file revision, persist and verify an independent copy of its content under `/system`. Keep the copy backing the current indexed revision available so reconciliation can recover that content after an external overwrite or deletion. The content copy must survive in-place changes to the ordinary file under `/data`.

The recovery guarantee starts when a revision is indexed and published. External content that appears and disappears between observations may never be indexed. History retention for older revisions remains a separate decision.

If retaining or verifying the new content fails, including when storage is full, publication of the new revision and its journal entry must wait. Preserve the prior indexed copy and surface the reconciliation failure. Cleanup and cross-filesystem crash recovery will be specified with the M2 recovery design.

## Verification

On temporary storage, index a file, overwrite its bytes in place externally, and verify recovery of the previous indexed bytes. Repeat for external deletion. Inject failure while persisting the new copy and verify that the previous indexed revision remains recoverable and no new revision is advertised.
