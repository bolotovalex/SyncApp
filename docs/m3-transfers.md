# M3 block transfer contract

The protocol uses bearer authentication. Upload identifiers are 32 lowercase hexadecimal characters generated from 128 random bits by the client. A transfer is scoped to the authenticated account and device session. On a replacement device session, reconcile the local queue with a snapshot before starting a new upload.

## Upload

1. Send `PUT /api/v1/sync/uploads/{upload}` with a JSON object containing `resource`, `path`, exactly one of `expected_revision` or `expected_absent: true`, and `manifest`.
2. Read `GET /api/v1/sync/uploads/{upload}` to obtain the missing zero-based block indexes. Send their raw bytes with `PUT /api/v1/sync/uploads/{upload}/blocks/{index}`. Any order is accepted.
3. Send an empty `POST /api/v1/sync/uploads/{upload}/commit`. A successful commit returns the published revision. Repeating the commit with the same identifier returns the stored outcome, subject to current permission. A stale precondition returns 409. A commit already in filesystem recovery returns 503.

The manifest contains `version: 1`, `size`, `digest` and an ordered `blocks` array of `{"size": ..., "digest": "..."}`. Digests are lowercase BLAKE3-256 hexadecimal strings. The total limit is 64 MiB. Every nonfinal block is 64 KiB to 4 MiB. The final block is 1 byte to 4 MiB. Empty files have zero blocks. Each block and the whole file are verified. The wire encoding is raw; identity encoding is supported.

The server stores blocks privately, keyed by transfer and position. Identical block retries are safe. A corrupt block or assembled file returns 422. Reusing the upload identifier with a different manifest, destination, or precondition returns 409. An active session has at most four uploads, with a server maximum of sixteen. Pending uploads expire 24 hours after creation; `DELETE /api/v1/sync/uploads/{upload}` cancels an active upload unless publication is pending. A successful outcome remains available for the configured sync retention window. After expiry, reconcile the prior attempt against a fresh snapshot and the persistent queue before issuing a new mutation. A missing upload returns 404.

## Metadata mutations

Use the existing storage endpoints for file and folder move, delete and restore, and folder creation. Send an `Idempotency-Key` header using the same 32-character format as an upload identifier. The scope is the server, account, device session and operation. The key binds the target, revision conditions, recursive flag and JSON fields. A duplicate returns the original successful response after rechecking permissions, including destination permissions for moves. A different request with the same retained key returns 409. Publication in recovery returns 503. Successful outcomes expire under the sync retention policy. The client must reconcile the previous attempt before resending an expired key, even when the server has already removed its outcome. Transfer-backed writes use the upload identifier for this purpose.

## Download

`GET /api/v1/sync/download/{resource}/{path...}?revision=…` returns the immutable revision and a manifest using 1 MiB blocks. The block download limit is 64 GiB. If the revision parameter is omitted, the current revision is selected. Fetch a block with the same endpoint plus `revision` and `block` query parameters. The client can fetch blocks independently and resume against the same revision even after the current revision changes. A revision removed by history retention returns 404. Persist and verify the manifest and use a new download if the old revision has expired.
