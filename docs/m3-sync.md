# M3 synchronization reads

The client uses a bearer session and a resource identifier for both endpoints. Each request checks current read access. Cursors are opaque and bound to the server, account, resource, and authorization generation. An authorization change invalidates existing cursors. A denied resource returns 403 before cursor validation.

## Snapshot

`GET /api/v1/sync/snapshot/{resource}` returns current committed files and folders below the resource root in lexicographic path order. Request the next page with the returned `next` cursor and optional `limit` (1–500, default 100). Each page is read in one SQLite transaction. If a journal publication changes the watermark during pagination, the server returns 409 and the client discards the partial snapshot and restarts. On the final page, `journal_cursor` resumes after the snapshot watermark. The client reconciles the complete snapshot with its persistent queue before replay.

## Journal

`GET /api/v1/sync/journal/{resource}?cursor=…` returns committed entries for the authorized resource in sequence order. `next` is the checkpoint to persist after applying the page. `has_more` indicates another page is already available. An empty page advances past unrelated committed changes without exposing their sequence numbers. Each upsert identifies the revision, and each delete identifies the retired revision. A journal entry can outlive its historical file bytes under the independent version policy.

File upserts include `digest` and `size` while the revision metadata is retained. If the replay client needs metadata that is no longer available, it obtains a fresh snapshot. A descendant operation can change an ancestor folder revision without a separate ancestor event.

An expired journal checkpoint returns 410. Obtain a fresh snapshot and reconcile pending operations before sending further mutations. Invalid cursors return 400. All errors are plain-text HTTP status messages.

## Retention

Administrators can get and put `{"retention_days":30}` at `/api/v1/sync/policy`. The accepted range is 1–3650 days. Reads enforce the replay expiry immediately. A background cleanup removes the expired contiguous journal prefix and records the last removed sequence. The same policy governs successful idempotency outcomes for [block transfers and metadata mutations](m3-transfers.md).

## WebSocket hints

Connect using `wss://<server>/api/v1/sync/events/{resource}` and the same bearer header as the REST API. The server sends `{"type":"journal_changed"}` immediately after connecting and when it observes a new committed entry for that resource. Multiple changes can produce one hint. Hints contain no file metadata or checkpoints; the client reads the journal from its last applied cursor, including on reconnect. Keep periodic reconciliation active if a connection or hint is missed. Only jobs with the on-change trigger use hints to initiate synchronization.

Send pong replies to WebSocket pings. The server does not accept application messages. It periodically checks current session and resource access and closes with code 1008 when access ends. The pre-upgrade status is 401 for missing authentication, 403 for denied access or origin, and 429 when the server connection limit is reached.
