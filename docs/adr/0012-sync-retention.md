# ADR 0012 — Journal and idempotency retention

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Retain committed journal entries and stored idempotency outcomes for 30 days by default. Measure retention from commit time and allow the server administrator to configure retention. Trash and file version retention have separate policies.

If a journal cursor can no longer be replayed, the client obtains a consistent snapshot and reconciles it with its persistent queue before continuing from the snapshot watermark.

After an idempotency outcome may have expired, the client must reconcile the previous attempt against current server state and the local queue before issuing another mutation. If the outcome remains ambiguous, keep the operation pending for resolution. A new mutation requires current authorization and revision preconditions. There is no replay guarantee beyond the configured retention window.

## Verification

Verify duplicate requests inside the retention window, expired cursor recovery, and queued operations with expired or ambiguous outcomes. Exercise a shortened retention window in tests and verify that reconciliation does not silently overwrite a concurrent edit.
