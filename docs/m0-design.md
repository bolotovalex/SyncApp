# M0 design

The decisions below establish the M0 contracts. Define operation-level and wire details in their owning milestones before implementation.

## Revisions, authorization, and replay

[ADR 0021](adr/0021-storage-and-sync-contracts.md) approves revision preconditions, permissions, journal ordering, idempotency, and path containment.

- Scope object identifiers, journal cursors, and request identifiers by stable server identity. Each file has an opaque revision that changes on mutation. An update, move, or delete supplies the observed revision. Creation and restore supply an explicit expected-absent destination. A move checks its destination as well as its source. Recursive deletion and folder moves use subtree revisions under [ADR 0011](adr/0011-subtree-revisions.md).
- Serialize mutations over affected source and destination trees. Check current actor permissions and preconditions in the same commit boundary as metadata publication. A stale revision yields HTTP 409. Return current metadata only if the caller can read it. For cross-folder moves, check source removal and destination write separately. Restore checks destination permissions independently of trash access.
- Append journal entries in the metadata transaction. Order entries by increasing committed sequence within a server. Bind opaque cursors to their authorization scope and invalidate them when that scope changes. A consistent initial snapshot has a fixed journal watermark. After snapshot completion, consume entries after that watermark. Expired cursors require a fresh snapshot reconciled against the local queue. WebSocket hints only wake eligible jobs.
- Scope idempotency keys to actor, device, and operation. Persist a canonical request digest and outcome with the mutation. Identical retries return the stored outcome subject to current authorization. Reusing the key with a different digest is rejected. [ADR 0012](adr/0012-sync-retention.md) defines retention and expiry behavior.

## Paths and transfers

- Address each path relative to an authorized folder. Reject absolute paths, empty components, dot segments, NUL, and ambiguous separators. Resolve components beneath an opened root with no symlink traversal. Verify replacement, rename, and deletion against anchored directories under the same mutation lock.
- Keep server names lossless. Report Windows case collisions, reserved names, and reparse points as per-item errors. Reject overlapping local job roots, including aliases to the same directory, under [ADR 0013](adr/0013-overlapping-local-sync-roots.md).
- Use the versioned manifest, BLAKE3 verification, resumable uploads, and immutable-revision downloads approved by [ADR 0020](adr/0020-block-transfers.md). Define block sizes, compression bounds, cancellation, and expiry behavior in M3.

## Crash recovery state machine

[ADR 0010](adr/0010-filesystem-publication-recovery.md) approves durable prepared-operation records and recovery before affected paths are exposed as consistent. The table outlines the transitions for M2.

| Durable state | Transition or recovery |
| --- | --- |
| Staged | Put final bytes on the destination filesystem, verify size and digest, sync the file, and retain the prior bytes before publication. Orphan staging files can be collected once their ownership is determined. |
| Prepared | Persist the operation, preconditions, affected paths, expected old and new identities, and retained prior bytes. Serialize reads and writes over affected paths while filesystem and database state differ. |
| Filesystem published | Publish with a same-filesystem rename and sync affected directories. The prepared record remains the recovery anchor. Cross-filesystem operations need separate source and destination publication steps with durable prior bytes for both sides. |
| Committed | Publish metadata, journal, and idempotency outcome together. Return success after filesystem durability and database commit. Cleanup can be retried. |

On startup, reconcile prepared records before serving affected paths. If the observed paths match the pre-operation state, abort or complete using the staged bytes. If they match the published state, finish the recorded commit. If an external change makes either inference unsafe, preserve the available bytes and quarantine the operation from further mutation pending reconciliation. Define detailed transition rules before implementing the affected M2 operations and verify them with cross-filesystem failure tests before accepting M2.

## External-change retention

[ADR 0009](adr/0009-external-change-retention.md) requires an independent verified copy under system storage before publishing an indexed revision. Reconciliation uses the prior retained bytes for recovery after external overwrite or deletion. Initial indexing, capacity estimation, and recovery and cleanup ordering still need detailed design.

## Threat model

| Boundary | Threat | Proposed control and acceptance evidence |
| --- | --- | --- |
| Network and first trust | Server impersonation or CA substitution | Verified fingerprint or trusted QR before pinning. Test that an unexpected CA and invalid TLS identity fail. |
| Tenant and device | Cross-user reads or mutations, replay, revoked credentials | Authorize each resource and each replay, rotate or revoke device credentials, and test tenant isolation and permission changes. |
| Filesystem | Traversal, links, external races, unexpected mounts | Root-anchored operations, conservative reconciliation, and fault tests on temporary storage. |
| Transfer and public links | Resource exhaustion, corrupted blocks, token exposure | Bound size and concurrency, verify integrity, scope and revoke tokens, and keep secrets out of logs. |
| Windows client | Local account boundaries and interruption of background work | Run the interface and synchronization in one process per signed-in user under [ADR 0004](adr/0004-windows-single-process.md). Verify continued background work after window close and recover the persistent queue on restart. |
| Host and recovery | Disk exhaustion, process failure, backup disclosure | Staged publication, durable operation records, restrictive permissions, and recovery drills. Host administrators and compromised endpoints can access data available to their accounts. |

## Follow-up by milestone

- Specify operation-level recovery transitions for M2 and wire representations and errors for M3.
- The implementation plan records the WinUI prototype and the SQLite WAL, rollback, reopen, and process-exit probe results.
- Defer final naming to release preparation and Android integration to M8.
