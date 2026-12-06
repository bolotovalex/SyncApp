# Personal Drive — project specification

Self-hosted Synology Drive alternative for personal and family use. Simple deployment, low resource consumption, reliable synchronization, MIT license, no telemetry or mandatory cloud services. Working name only.

## Scope and architecture
Stage 1: Linux server, full web file client and administration, native Windows client. Stage 2: Android, LAN discovery (mDNS candidate), multiple independent servers per client. Later: on-demand files, Explorer/Dolphin integration, automatic Android photo backup. Linux GUI/CLI and macOS are optional future work.

Stack: Go server, SQLite WAL, REST `/api/v1` with OpenAPI, WebSocket change hints, Vue 3 embedded static assets, and a native Windows client in C# and WinUI 3. The Windows client hosts the [C# synchronization library](docs/adr/0008-csharp-sync-engine.md). Kotlin/Jetpack Compose is proposed for Android. Android engine integration is pending design. Qt 6 Widgets is a future Linux candidate. BLAKE3 for content integrity, Argon2id for passwords, optional Zstandard transfer compression. No Electron, Wails, Tauri or WebView in native clients. English source/configuration; English and Russian UI.

## Deployment and storage
One Docker Compose service; no PostgreSQL, Redis or runtime Node.js dependency. Minimal YAML: `server.host` (0.0.0.0), `server.port` (8443), `storage.data` (/data), `storage.system` (/system), `tls.mode` (auto/custom/proxy), `tls.cert_file`, `tls.key_file`. Mount configuration read-only and both storage roots persistently. Bootstrap database, directories and certificates automatically; settings in SQLite, editable via web UI where feasible without restart. Preserve state during upgrades and migrate safely.

Store original files in `/data/users` and `/data/shared`; database, certificates, versions, trash, staging, backups and logs under `/system`. No integrated SMB/NFS. Detect external edits with inotify plus reconciliation scans. Before publishing an indexed revision, persist an independent verified copy under `/system` for recovery after external overwrite or deletion, as specified by [ADR 0009](docs/adr/0009-external-change-retention.md). Use durable prepared-operation records to reconcile interrupted publication, including cross-filesystem moves, under [ADR 0010](docs/adr/0010-filesystem-publication-recovery.md). Encryption at rest is deferred under [ADR 0017](docs/adr/0017-defer-encryption-at-rest.md).

## Synchronization
Multiple independent folder-pair jobs; offline queue, reconnect, resume, initial and periodic scans, hidden files, exclusions, renames/moves. Directions: two-way (deletes both ways), upload-only (deletes toward server), download-only (deletes toward client), backup (no propagated deletes). Triggers independently selected per job: on change, scheduled, manual. Scheduled jobs run at an interval in minutes or daily at a local device time. Missed occurrences are coalesced into one catch-up run when the client is available again under [ADR 0016](docs/adr/0016-sync-scheduling.md). Sync Now available in every mode. No fixed latency target; debounce incomplete writes. Scheduled/manual jobs must not propagate changes merely because an event arrived.

Use durable local SQLite state, known revisions, journal cursors and operation queues. WebSocket only signals changes; reconcile from the journal. Retain journal entries and idempotency outcomes for 30 days by default, configurable by the server administrator. Use a fresh snapshot after journal cursor expiry and reconcile old operations before retrying them under [ADR 0012](docs/adr/0012-sync-retention.md). Block transfers from stage 1, adaptive block sizes, resumable and parallel transfers, optional compression, per-block and whole-file integrity, staged atomic publication. Do not rely on timestamps alone. Reject equal or nested local job roots on the same device, including aliases, under [ADR 0013](docs/adr/0013-overlapping-local-sync-roots.md). Define case collisions, invalid Windows names, symlinks, locked files and delete/edit races before implementation.

Only clients detect and resolve sync conflicts. Server atomically checks expected revision and returns HTTP 409 on mismatch, never selects a winner or generates conflict copies itself. Recursive deletion and folder moves require the observed subtree revision, which changes when any descendant is mutated under [ADR 0011](docs/adr/0011-subtree-revisions.md). Clients keep both versions by default and let the user explicitly choose the local or server version. Conflicts that cannot be safely resolved automatically stay pending without blocking unrelated files, as specified by [ADR 0014](docs/adr/0014-client-conflict-policy.md). Web operations report concurrent-write rejection without silently overwriting.

## Trash and versions
Server trash defaults to 30 days (confirmed); configurable including indefinite retention, manual and automatic cleanup. Retain original path, deletion time and actor when known. Restore files/folders through web and native clients; journal restoration. Never silently overwrite occupied paths. Version history defaults to up to 30 days and at most 20 previous versions per file. The administrator can configure both limits independently of trash retention under [ADR 0015](docs/adr/0015-version-history-retention.md). No mass-deletion safeguards or confirmation. Trash is not backup.

Stage 1 documents an offline backup and restore procedure for both storage roots. The release acceptance includes a restore drill under [ADR 0018](docs/adr/0018-server-backup-scope.md).

## Identity, network and security
Multiple users, personal/shared folders, groups, per-user permissions (read/write/manage), quotas, invitation registration, device management and revocable tokens, optional TOTP and recovery codes, login rate limiting, audit. Public file/folder links with random tokens, optional password/expiry, revocation and anonymous download.

Auto TLS creates persistent private CA and server certificate; renew leaf certificates. Custom certificate and reverse-proxy modes supported. First connection verifies CA fingerprint or trusted QR, then pins trust inside client without OS-wide CA import. Unexpected CA change blocks connection. Never transmit private CA key. Browsers need trusted CA or public certificate. Support LAN, internet, VPN, IP/domain and local/external endpoints with verified server identity. Stage 1 manual connection and one server; stage 2 discovery and multiple servers. Namespace credentials, trust, jobs and queues by stable server identity from the start.

## Web client
Same API as native clients. Full user file manager: browse, upload/download files and folders, drag/drop, create/copy/move/rename/delete, metadata, filename search, image/video/PDF/text preview, versions, trash, public links, devices and account settings. Journal all mutations. No browser background folder sync. Admin: dashboard, users/invitations/groups, permissions, quotas, storage, devices, sync settings, versions/trash, network/security, maintenance/logs.

## Windows

The native Windows client uses C# and WinUI 3 under [ADR 0003](docs/adr/0003-windows-client-winui.md). Stage 1 supports Windows 10 22H2 and Windows 11 under [ADR 0006](docs/adr/0006-windows-10-support.md). The standalone browser provides access to the server web client.
The Windows client requires jobs, pause/resume, manual sync, queue, logs, conflict handling and offline operation. The interface and synchronization run in one process per signed-in user under [ADR 0004](docs/adr/0004-windows-single-process.md). Closing the window hides it and keeps synchronization active. The notification-area icon provides Open and Exit commands. Startup at Windows sign-in is configurable per user and disabled by default, as specified in [ADR 0005](docs/adr/0005-windows-tray-and-startup.md). Ship an MSI installer in Stage 1 and defer the EXE installer under [ADR 0007](docs/adr/0007-windows-msi-installer.md). Explorer integration is deferred.

## Android
Native file manager and sync jobs, SAF folder selection, upload/download, offline state, conflict UI, notifications, WorkManager and foreground service when permitted. On-change and scheduled sync subject to OS restrictions; do not promise continuous or immediate background execution. APK. Validate the selected engine integration before adopting it.

## API and repository
Suggested API groups: server/info, auth, users, groups, devices, folders, files, sync, uploads, versions, trash, shares, search, settings, events, health. Suggested tables: users, groups, group_members, devices, sessions, invitations, folders, permissions, files, file_versions, file_blocks, change_log, trash, uploads, share_links, settings, audit_log. These are proposals, not frozen contracts. Require authorization, idempotency, safe paths and recovery.

Repository: server/, sync-core/, protocol/, clients/windows/, clients/android/, web/, deployment/, tests/, docs/. Update notifications only; no mandatory automatic updates.

## Acceptance and open decisions
Stage 1: Compose installation, Windows installer, app-local CA trust, multiple Windows devices, all directions/triggers, full web file client, conflict preservation, trash/versions, recovery from network/process failures, Obsidian folder sync. Stage 2: Windows/Android interoperability, Android background limitations, discovery and isolated server connections.

Provisional targets, not guarantees: idle server <=100 MB RAM, background Windows client <=50 MB, 1M files, 20 users, 50 devices, near network/disk throughput. No fixed sync latency.

Stage 1 uses `/healthz` and local logs for diagnostics. Prometheus integration and configurable bandwidth limits are deferred. The Windows client notifies users about conflicts and errors that require action, under [ADR 0019](docs/adr/0019-stage-1-operational-scope.md).

The [block transfer design](docs/adr/0020-block-transfers.md) defines verified manifests, resumption, and revision-bound publication and downloads. The [M3 transfer contract](docs/m3-transfers.md) specifies block sizes, wire formats, and retention.

[ADR 0021](docs/adr/0021-storage-and-sync-contracts.md) defines mutation preconditions, journal replay, idempotency, and path containment. Detailed recovery algorithms and database/API representations belong to M2 and M3. Final naming and Android engine integration are deferred to release preparation and M8 respectively. No full-text search, server-side sync conflict resolution, mass-deletion guard, integrated Samba or telemetry.
