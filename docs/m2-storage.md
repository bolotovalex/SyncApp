# M2 storage contract

## Personal resources

The storage routes also accept `personal:<account-id>`, using the numeric ID returned by `/api/v1/auth/me`. Personal files live under `/data/users/<account-id>`. Only the owning account can access its files, folders, history, and trash. Shared grants and administrator status do not confer access. The server creates the personal root on its first authorized write. External files placed in an existing personal root are attributed to its owner for quota usage. Moves between personal and shared resources require write access on both sides. A move into personal storage transfers quota ownership to that account, with a durable reservation before publication. Moves into a shared resource preserve file ownership.

## Initial shared-file indexing

The operator creates a shared folder under `/data/shared/<resource>`. The resource identifier is the one used by the M1 grant API. Indexing reads an existing regular file without changing it. It rejects symlinks, hard-linked files, nested mount crossings, and ambiguous relative paths. The data root and system root are operator-controlled directories. The Linux kernel must support `openat2` and procfs file descriptors.

| Request | Behavior |
| --- | --- |
| POST /api/v1/storage/{resource}/{path...} | Index the existing file. Requires manage access on the resource and an administrator token. Use `If-None-Match: *` for initial indexing or `If-Match` with the current quoted revision to index an external update. The successful JSON response includes the new revision, size, and BLAKE3 digest. |
| GET /api/v1/storage/{resource}/{path...} | Return the currently indexed bytes and ETag, using the retained revision. An optional `revision` query parameter selects a retained revision of the same path. Requires read access on the resource. |

A missing write precondition is 428 and a stale one is 409. Authorization precedes revision checks. The revision is opaque. The response includes the file size and BLAKE3 digest. This endpoint set is limited to indexing and reading shared files. It does not expose file or folder mutation.

## Publication of indexed revisions

1. Reopen the original beneath the anchored data root with no symlink or mount traversal. Check that the opened file is regular.
2. Copy to a private file under `/system/retained`, hash the bytes, and reject the result if the source descriptor or reopened path indicates a concurrent change. Synchronize and verify the private copy.
3. Synchronize the retained directory before committing the new metadata, ancestor revisions, and journal entry together. Recheck the session, permission, and expected revision inside that SQLite transaction.
4. On failure before metadata commit the old indexed revision remains current. A failed operation may leave an unreferenced private copy. Cleanup of unreferenced content and version retention belongs to the later M2 cleanup work.

This sequence does not mutate the working tree. Operations that modify it require the prepared-operation state machine in ADR 0010 and separate fault-injection tests.

## Create an ordinary shared file

`PUT /api/v1/storage/{resource}/{path...}` accepts a raw request body and requires write access and `If-None-Match: *`. The current endpoint accepts files up to 64 MiB. Parent folders must already exist. The authenticated uploader is charged for the current indexed size of files created through this endpoint.

The server synchronizes an independent retained copy and a private staging file on the destination filesystem, then commits a prepared record with the staged inode identity. It rechecks authorization, quota, and the expected-absent condition before a no-replace rename. The destination directory and private staging directory are synchronized before metadata and the journal are committed together.

`POST /api/v1/storage-restore/{resource}/{path...}` uses the same creation rules and size limit to restore a retained version to a free location within the same resource. Supply `source_path` and `revision` in JSON and `If-None-Match: *` in the request header. The source must be readable and the destination writable.

On restart, a staging file that is still present indicates that publication did not consume it. Abort that operation and remove the private staged file. If staging is absent and the destination has the prepared inode and verified bytes, replay the metadata commit. If neither condition holds, preserve the retained bytes and block changes to the affected path and its ancestors or descendants until reconciliation.

## History retention

Administrators can read and update the policy at `/api/v1/storage-policy/history` with `max_age_days` and `max_previous_versions`. A zero value retains no previous versions. The server applies both limits at startup and periodically while running. The age starts when a newer revision supersedes the version. The current revision and prepared copies remain available. History cleanup does not delete ordinary files.

## Recovery requirements for remaining mutations

| Mutation | Prepared record and publication | Recovery |
| --- | --- | --- |
| Move between filesystems | Prepare a checked and synchronized destination copy and preserve the source bytes independently before either publication step. Confirm the destination before retiring the source. | Finish each publication step idempotently from the persisted record. If either path contains an unexpected identity, preserve the available bytes and block both paths. |

Folder operations apply subtree revision preconditions to the entire affected tree. Trash entries must protect referenced copies from history cleanup before trash mutations are enabled.

`DELETE /api/v1/storage/{resource}/{path...}` requires write access and the exact quoted `If-Match` revision. The server verifies both the working file and its retained copy, records the expected inode, then renames the working file into private staging. It commits the trash record and delete event only after the staging file and source directory are synchronized. Recovery aborts a deletion that did not move the expected file, finishes a verified staged deletion, and preserves both paths on ambiguity. A file changed externally must be reconciled before deletion against its newer revision.

## Replace an indexed shared file

Replacement uses the same raw-body `PUT` endpoint with the exact quoted `If-Match` revision. The server verifies the old working file and its retained copy and records both inode identities before atomically exchanging the working and staging paths. It commits only after verifying the new file and the displaced old file. The quota applies to the existing owner, or to the writer if the file had no charged owner. Growth reserves only its additional bytes while publication is pending. Recovery completes a verified exchange, aborts a verified unperformed exchange, and preserves both paths when their identities or digests disagree with the record.

## Move an indexed shared file

`POST /api/v1/storage-move/{resource}/{path...}` accepts `destination_resource`, `destination_path`, and `destination_absent: true` in JSON. It requires the exact source revision in `If-Match`, write grants on both resources, and an existing destination parent within the anchored data root.

An atomic no-replace rename on one filesystem preserves the ordinary file's identity and ownership. When the source and destination resource roots are mounted on separate filesystems, the server first stages, verifies, publishes and synchronizes a destination copy. Only then does it move the source file into the private staging directory on the source mount. The source disappears from the current index, its previous revision remains in history, and the destination receives a new revision. Both journal entries commit together. Recovery verifies the recorded inodes and BLAKE3 content before completing an interrupted move. Occupied destinations return 409. Ambiguous source or destination states remain protected by the prepared record.

The operator may mount a separate filesystem at a resource root, such as `/data/shared/archive`. File and folder mutations stage working bytes on the resource filesystem so publication can use an atomic rename. Traversal across mount points inside a resource remains blocked. The reserved `.personal-drive-mount-stage` directory holds private recovery files on that mount. Independent retained versions stay under `/system`. Mounting another view of the same filesystem at a resource root is outside this configuration.

`POST /api/v1/storage-folder-move/{resource}/{path...}` uses the same destination JSON and requires the source subtree revision. The complete indexed directory tree must match ordinary storage. The server verifies both resource permissions. Within one filesystem it renames the source tree without replacing an occupied destination. Across filesystems it stages the full tree, including empty directories, on the destination mount and verifies its recorded inode and contents. One no-replace rename publishes the copy. The server synchronizes the destination before retiring the source into private staging. It records both sides of the journal, quota ownership and verified staging cleanup in the same transaction. Recovery aborts an unpublished move and can finish a verified published move. The two paths are blocked when recovery cannot determine the outcome safely.

## Periodic reconciliation of indexed files

The periodic reconciliation pass checks indexed paths under the anchored data root and discovers new regular files in shared resources. When file identity or metadata changes, verify the resulting bytes and publish an external revision only if its content differs. File identity and metadata skip unnecessary reads, while BLAKE3 determines content changes. A second check in the publication transaction is required before retiring a missing indexed path. Inaccessible paths, missing resource roots, symbolic links, paths with pending writes, and other ambiguous observations remain indexed. The server verifies the retained copy and records external changes with an unknown actor. The ordinary data tree is untouched.

Linux inotify watches on confined directories wake reconciliation after relevant changes. Events are coalesced, and the periodic pass remains active when watches or events are unavailable. Discovery also indexes empty external folders. Confirmed missing folders are retired from descendants to ancestors after their files have been reconciled. A missing resource root remains ambiguous.

`GET /api/v1/storage-trash/{resource}` lists up to 100 newest trash entries visible under the caller's current read grant. The existing restore endpoint accepts the original path and revision from a trash entry. Trash retains copies for 30 days by default, independently of history limits. Administrators can read or set `max_age_days` using `/api/v1/storage-policy/trash`. A null value disables automatic expiration.

`DELETE /api/v1/storage-trash/{resource}/{revision}` removes an individual file or folder trash entry. It requires a manage grant. A file revision may remain available through independent version history. Private staged bytes are queued for verified cleanup.

## Create and read a folder revision

`PUT /api/v1/storage-folders/{resource}/{path...}` creates an empty folder beneath an existing parent. It requires a write grant and `If-None-Match: *`. The client receives the new revision. `GET` at the same path requires a read grant and returns the current indexed folder revision.

`GET /api/v1/storage-children/{resource}/{path...}` lists indexed immediate children in name order. Use a trailing slash after the resource for its root. If the response includes `next`, pass it as `after` with the returned folder revision quoted in `If-Match`. A changed folder returns 409 and the listing must restart.

The server synchronizes an empty private staging directory and records its inode before a no-replace rename. After syncing the destination and staging parents, it records the folder, updates ancestor revisions, and appends a directory event in one transaction. Startup recovery finishes only a publication with the expected destination inode. It can discard an unconsumed empty private directory. Ambiguous filesystem observations block affected mutations.

`DELETE /api/v1/storage-folders/{resource}/{path...}` requires write access and the exact quoted folder revision in `If-Match`. It handles empty folders. A nonempty or changed folder returns 409. An ambiguous post-rename observation preserves the staged directory and blocks affected paths. Empty folders in trash can be restored to an absent path in the same resource using `POST /api/v1/storage-folder-restore/{resource}/{path...}`, the recorded `source_path` and `revision`, and `If-None-Match: *`.

With `recursive=true`, deletion verifies the complete indexed tree against the working directory and its retained copies, then uses the same durable staging rename. The server rejects stale or unindexed contents. It publishes the file and folder trash entries and journal events in a single transaction. The folder restore endpoint can restore an archived tree, including indexed empty directories, to a free path. The whole tree is staged and verified, quota is checked, and a single no-replace rename publishes it. Older trash records without a tree archive still support individual file recovery.
