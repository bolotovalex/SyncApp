# M3 synchronization reads

The client uses a bearer session and a resource identifier for both endpoints. Each request checks current read access. Cursors are opaque and bound to the server, account, resource, and authorization generation. An authorization change invalidates existing cursors. A denied resource returns 403 before cursor validation.

## Snapshot

`GET /api/v1/sync/snapshot/{resource}` returns current committed files and folders below the resource root in lexicographic path order. Request the next page with the returned `next` cursor and optional `limit` (1–500, default 100). Each page is read in one SQLite transaction. If a journal publication changes the watermark during pagination, the server returns 409 and the client discards the partial snapshot and restarts. On the final page, `journal_cursor` resumes after the snapshot watermark. The client reconciles the complete snapshot with its persistent queue before replay.

## Journal

`GET /api/v1/sync/journal/{resource}?cursor=…` returns committed entries for the authorized resource in sequence order. `next` is the checkpoint to persist after applying the page. `has_more` indicates another page is already available. An empty page advances past unrelated committed changes without exposing their sequence numbers. Each upsert identifies the revision, and each delete identifies the retired revision. A journal entry can outlive its historical file bytes under the independent version policy.

An expired journal checkpoint returns 410. Obtain a fresh snapshot and reconcile pending operations before sending further mutations. Invalid cursors return 400. All errors are plain-text HTTP status messages.

## Retention

Administrators can get and put `{"retention_days":30}` at `/api/v1/sync/policy`. The accepted range is 1–3650 days. Reads enforce the replay expiry immediately. A background cleanup removes the expired contiguous journal prefix and records the last removed sequence. Client mutation idempotency is a separate M3 deliverable.
