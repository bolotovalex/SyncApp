# Implementation plan

Inspect the repository and acceptance evidence before changing milestone status. Complete acceptance gates in order. Stage 1 includes M0–M7; Stage 2 includes M8–M9. Do not treat this plan as authorization to implement all milestones in one run.

| Milestone | Depends on | Status |
|---|---|---|
| M0 Design and prototypes | — | DONE |
| M1 Server foundation | M0 | DONE |
| M2 Durable storage | M1 | DONE |
| M3 Sync protocol | M2 | DONE |
| M4 Portable sync engine | M3 | IN PROGRESS |
| M5 Web client | M2, M3 | IN PROGRESS |
| M6 Windows client | M4 | NOT STARTED |
| M7 Stage 1 release | M5, M6 | NOT STARTED |
| M8 Android | M7 | NOT STARTED |
| M9 Discovery and multi-server | M7, M8 | NOT STARTED |

## M0 — Design and prototypes
- [x] Establish repository, MIT license, build tooling, CI configuration and ADR template.
- [x] Prototype the native C# / WinUI 3 client on Windows, including folder selection and continued background work after window close. Validate the SQLite driver and container build.
- [x] Specify revisions, journal ordering, idempotency, permissions, path rules, crash recovery, block protocol and external-change retention.
- [x] Obtain approval for Stage 1 architecture decisions and identify detailed decisions deferred to their owning milestones.
Gate: documented contracts, threat model, recovery state machine and successful feasibility tests. No production claims based on prototypes.

## M1 — Server foundation
- [x] Go service, configuration validation, health endpoint, SQLite migrations, graceful shutdown, Compose.
- [x] Persistent server identity, CA bootstrap/renewal, custom/proxy TLS, first-admin setup.
- [x] Users, groups, invitations, tokens, TOTP, authorization, audit and quota configuration.
Gate: fresh install and restart preserve state; authentication, revocation and cross-user denial tests pass; no secrets in logs.

## M2 — Durable storage
- [x] File metadata, safe path resolution, CRUD, revision preconditions, durable journal. Verify that a committed descendant mutation invalidates a stale recursive delete or folder move per ADR 0011.
- [x] Staged writes, durable prepared-operation records and repeatable recovery per ADR 0010, disk-full handling, trash (30 days), versions and restore.
- [x] External watcher and reconciliation with verified independent copies per ADR 0009. Test that failed retention preserves the previous indexed revision and prevents publication of a new one.
- [x] Apply configurable version history retention per ADR 0015 and verify that cleanup preserves content still referenced by live revisions, trash, and prepared operations.
Gate: fault injection at filesystem/database boundaries, external overwrite/delete recovery, permission and traversal tests; no acknowledged data loss under tested failure model.

## M3 — Sync protocol
- [x] OpenAPI contracts, snapshot/cursor pagination, journal replay, and recovery after cursor and idempotency outcome expiry per ADR 0012.
- [x] Block manifests, integrity checks, resumable upload/download, idempotent commit and cancellation per ADR 0020. Define block sizes, wire formats, cancellation and expiry in the M3 contract.
- [x] WebSocket hints with reconnect and missed-event handling.
Gate: duplicate requests, stale revisions (409), interrupted transfers, corrupted blocks and missed hints tested. Server never resolves conflicts.

## M4 — Portable sync engine
- [ ] Implement a C# library independent of WinUI, with an independent test suite and the M3 server protocol as its interoperability boundary.
- [ ] Local SQLite, persistent queue, scan/diff, revision tracking, portable filesystem abstraction.
- [ ] Four directions, three triggers, manual override, pause/resume, exclusions.
- [ ] Interval and daily local-time schedules with one catch-up run after missed occurrences per ADR 0016.
- [ ] Reject overlapping local job roots, including aliases and changes to root resolution, per ADR 0013.
- [ ] Client conflict policies per ADR 0014, rename/delete races, case collisions, locked files and offline recovery.
Gate: deterministic two-client integration tests for every direction/trigger, conflict preservation and restart recovery. No event-triggered transfer in manual/scheduled mode outside an explicit run.

## M5 — Web client
- [ ] Embedded Vue assets, bilingual UI, user and admin views.
- [ ] Full file manager, folder transfers, previews, search, links, trash/versions, devices and settings.
Gate: browser E2E tests for user/admin permissions, file operations, journal propagation and concurrent-write rejection. No background browser sync.

## M6 — Windows client
- [ ] Native C# / WinUI 3 client with one process per user, background synchronization after window close, notification-area Open and Exit commands, optional per-user startup at sign-in disabled by default, and an MSI installer.
- [ ] Server trust onboarding, job editor, file access, conflicts, notifications for actionable conflicts and errors, logs and queue.
- [ ] Windows filesystem edge cases and lifecycle tests.
Gate: verify MSI installation, upgrade, uninstall, sign-in startup, close-window sync, and reboot recovery on Windows 10 22H2 and Windows 11. Verify two-device sync and the Obsidian workload.

## M7 — Stage 1 release
- [ ] End-to-end Compose + Windows + web tests; security review; resource measurements.
- [ ] Upgrade/migration and recovery drills, documentation, reproducible release artifacts and checksums.
- [ ] Document offline server backups and verify restore of both storage roots into fresh temporary roots per ADR 0018.
Gate: all stage 1 acceptance criteria in PROJECT_SPEC.md met, unresolved defects documented, no known critical data-loss or security defect.

## M8 — Android
- [ ] Decide whether to reuse the Stage 1 engine or implement the server protocol independently. Prototype the selected integration with SAF.
- [ ] Native Compose UI, file manager, jobs, secure credential storage, WorkManager and permitted foreground execution.
- [ ] Test offline, revoked SAF access, process death, battery restrictions, Windows interoperability and APK installation.
Gate: real Android device tests; documented background behavior; no promise of continuous execution.

## M9 — Discovery and multi-server
- [ ] LAN discovery without automatic trust; manual fallback.
- [ ] Independent server profiles, credentials, CA pins, jobs and queues; migrate existing single-server state.
Gate: two-server isolation, duplicate names, untrusted advertisements, endpoint switching and migration tested.

## Deferred backlog
Encryption at rest, built-in server backup scheduling and export, configurable bandwidth limits, Prometheus integration, Windows EXE installer, on-demand files, shell integration, photo backup, Linux GUI/CLI and macOS. Do not implement without explicit scope approval.

## Completion record
For each milestone record date, commit or change reference, acceptance evidence, commands and results, outstanding risks and approved ADRs. Mark BLOCKED when dependencies or platform tests are unavailable; never mark DONE based on unexecuted tests.

### M0 progress — 2026-12-01

The initial working tree contains the MIT license, ADR template, M0 design draft, and a Go container smoke probe with GitHub Actions configuration.

- `git init` succeeded. The working tree has no commits.
- `go version` could not run because Go was unavailable. HTTPS requests to the Go distribution and module proxy failed from the shell.
- `dotnet --info` reported runtimes and no SDKs.
- `docker build --tag personal-drive-m0 prototypes/container` failed before compilation because the Docker Engine pipe was unavailable.
- The CI workflow has not run. The SQLite and WinUI/Go IPC prototypes, local toolchain checks, and design approvals are outstanding. No ADR has been approved.
- Retry after Docker Desktop started: both the default and Docker Desktop Linux engine pipes were present and denied access from the workspace shell. The build did not reach compilation.
- With authorized access to Docker Desktop Linux Engine, the container probe built successfully using the golang:1.26-alpine builder. Running the image returned Personal Drive M0 container probe: linux/amd64 with exit code 0. SQLite WAL and Windows feasibility checks remain open.

### M0 SQLite feasibility

- The prototype pins `modernc.org/sqlite` v1.64.0 as a candidate. The Linux amd64 WAL test uses a temporary database and verifies a consistent reader snapshot during a writer commit, rollback, and persistence across close and reopen.
- `gofmt -w main.go sqlite_test.go`, `go vet ./...`, and `go test -v -count=1 ./...` succeeded in the Linux Go container with CGO disabled. `docker build --tag personal-drive-m0 prototypes/container` reran the SQLite test with read-only module resolution. The build and subsequent container run both succeeded.
- WinUI 3 and Go IPC feasibility, design approvals, and crash recovery validation remain open. The SQLite test covers clean reopen and transaction behavior. The M0 gate stays blocked.

### M0 Windows IPC feasibility

- Added a Go named-pipe probe with a DACL granting access to the process user's SID, a fixed-size request and response, and an I/O deadline. The probe exercises a same-user round trip with separate client and server handles.
- `go vet ./...` and `go test -c -o ipc.test.exe` succeeded in the Go container targeting Windows amd64. Running the test executable on Windows passed `TestSameUserRoundTrip`. The Windows CI job is configured and has no recorded run.
- WinUI 3 integration and cross-user denial are still unverified. No .NET SDK or MSBuild is available locally. Design approvals are still outstanding, so M0 remains blocked and its dependent milestones remain pending.
- Docker-only toolchain: `docker build --output type=local,dest=build/windows-ipc prototypes/windows-ipc` succeeded using Docker Desktop Linux Engine. The build ran Go vet and cross-compiled a Windows amd64 test executable. The Windows Engine endpoint did not return a version during the check, so native container execution and WinUI 3 build remain unverified.
- `docker build --output type=local,dest=build/windows-ipc-dotnet prototypes/windows-ipc/dotnet` published the .NET 10 console probe with warnings treated as errors. With `PERSONAL_DRIVE_DOTNET_PROBE` set to the absolute path of the published `Probe.dll`, the Docker-built test executable passed both Go and .NET same-user pipe round trips on Windows using the installed .NET runtime. WinUI integration and cross-user denial remain unverified.

### M0 process-exit recovery and Windows build check

- `docker build --tag personal-drive-m0 prototypes/container` passed both SQLite WAL tests on Linux amd64. The new subprocess test exits with an open database and transaction. On reopen, SQLite recovers the committed row and discards the uncommitted row. `docker run --rm personal-drive-m0` succeeded. This test covers the database boundary of process failure.
- The Windows Docker Engine version request timed out after 12 seconds. The Linux engine remains available. The [Windows UI proposal](docs/adr/0001-windows-client-ui.md) awaits approval. M0 remains blocked by the WinUI prerequisite and unresolved design decisions.

### M1 HTTPS foundation

- [ADR 0002](docs/adr/0002-defer-dotnet-client.md) defers WinUI and .NET. Current scope is the Go server, native Windows agent, and standalone browser client. Windows job management and remaining M0 design decisions are open.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, YAML validation tests, verified HTTPS health and shutdown tests, and the Linux server build.
- A temporary Compose server with a test certificate returned HTTP 200 and `{"status":"ok"}` from `GET /healthz` with certificate verification enabled. The first launch exited before the health check. The retry provided read access to the disposable test key for the container user and passed.
- This is a partial M1 implementation. SQLite migrations, persistent identity, additional TLS modes, accounts, authorization, and persistent storage remain open. No acceptance gate has been marked complete.

### M1 durable identity and administrator dashboard

- Implemented transactional SQLite WAL migrations, a persistent server identity, offline first-administrator provisioning with Argon2id, and an English/Russian dashboard protected by HTTPS authentication. The database lives on the Compose system volume.
- Auto TLS now provisions a persistent local CA and renews short-lived server certificates. The offline CA export returns the public certificate. Custom TLS remains available through the Compose override.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all four Go tests. In a separate Compose project, two auto-TLS runs accepted the same trusted CA and administrator, returned 401 to an anonymous request and 200 to an authenticated request, and displayed the same server identity.
- Windows curl with Schannel rejected the auto-TLS leaf because the private CA has no revocation endpoint. The Docker smoke test used a Go HTTPS client with certificate chain and hostname verification. Browser trust behavior on Windows and public deployment remain unverified.
- M1 remains in progress. Multi-user accounts, invitations, device tokens, TOTP, permissions, quotas, audit, and proxy TLS are open. M2 and later acceptance gates remain pending. Recovery, prior-content retention, and synchronization contracts still need approved design before dependent features can be accepted.

### M0 Windows IPC access check — 2026-12-05

- The Windows Go probe now checks that attempting to open a transient per-user pipe while impersonating an anonymous token returns access denied.
- On Windows with Go 1.26.0, `gofmt -l pipe_windows_test.go` reported no files, `go vet -mod=readonly ./...` passed, and `go test -mod=readonly -v -count=1 -timeout=15s ./...` passed the anonymous denial and same-user round-trip checks. The optional .NET test was skipped because its probe path was unset.
- M0 remains blocked pending the second-user Windows check and approval of the remaining design decisions.

### M0 Windows client architecture — 2026-12-05

- [ADR 0003](docs/adr/0003-windows-client-winui.md) approves C# and native WinUI 3 for Windows and removes the Go client component. The process model, startup, minimum OS, installer, and M4 engine design remain open. The WinUI feasibility gate is pending.

### M0 WinUI feasibility — 2026-12-06

- Added the [WinUI probe](prototypes/windows-winui/README.md) with a native WinUI 3 window, folder picker, and a single-process lifecycle. Closing the window hides it while a background task checks the selected path. The probe then shows the result and exits on a second close.
- `dotnet build prototypes/windows-winui/WinUIProbe.csproj` passed on Windows x64 with .NET SDK 11.0.100 and with no warnings or errors. A local UI Automation check launched the built executable, selected a temporary folder, confirmed that the window disappeared while the process stayed active, observed the completed background check, and verified a clean exit.
- The probe verifies the single-process option on the test machine. M0 remains blocked pending approval of the remaining architecture and design decisions. This run does not establish a minimum Windows version or verify installation, startup, IPC, or server synchronization.

- [ADR 0004](docs/adr/0004-windows-single-process.md) approves one Windows process per user. The documented WinUI, container, and SQLite feasibility checks satisfy the prototype checklist item. M0 remains blocked on the remaining design decisions.
- [ADR 0005](docs/adr/0005-windows-tray-and-startup.md) approves notification-area commands and opt-in startup at sign-in. Implementation and acceptance tests are tracked in M6.
- [ADR 0006](docs/adr/0006-windows-10-support.md) requires Windows 10 22H2 and Windows 11 support in Stage 1. Windows 10 22H2 is the approved minimum. Compatibility tests on this baseline are pending.
- [ADR 0007](docs/adr/0007-windows-msi-installer.md) selects MSI for Stage 1 and defers the additional EXE installer.
- [ADR 0008](docs/adr/0008-csharp-sync-engine.md) selects a standalone C# library for M4, hosted in the WinUI process. Android engine integration is deferred to M8.
- [ADR 0009](docs/adr/0009-external-change-retention.md) approves independent verified copies of indexed revisions for external-change recovery. Detailed recovery ordering and the remaining M0 contracts are pending.
- [ADR 0010](docs/adr/0010-filesystem-publication-recovery.md) approves durable prepared-operation records and recovery after interrupted filesystem publication. Operation-level transitions and fault-injection tests remain pending.
- [ADR 0011](docs/adr/0011-subtree-revisions.md) approves subtree revisions and stale recursive-operation rejection. M2 implementation and race tests remain pending.
- [ADR 0012](docs/adr/0012-sync-retention.md) approves configurable 30-day default retention for journal entries and idempotency outcomes, with snapshot and queue reconciliation after expiry.
- [ADR 0013](docs/adr/0013-overlapping-local-sync-roots.md) prohibits equal or nested local job roots on one device, including aliases.
- [ADR 0014](docs/adr/0014-client-conflict-policy.md) approves keeping both versions by default, explicit local/server selection, and manual resolution without blocking unrelated files.
- [ADR 0015](docs/adr/0015-version-history-retention.md) approves a 30-day and 20-previous-version default for file history, configurable independently of trash.
- [ADR 0016](docs/adr/0016-sync-scheduling.md) approves interval and daily local-time schedules with coalesced catch-up.
- [ADR 0017](docs/adr/0017-defer-encryption-at-rest.md) defers encryption at rest beyond Stage 1 and retains verified HTTPS for connections.
- [ADR 0018](docs/adr/0018-server-backup-scope.md) approves offline administrator-operated backups and an M7 restore drill. Built-in scheduling and external export are deferred.
- [ADR 0019](docs/adr/0019-stage-1-operational-scope.md) approves local health diagnostics and actionable Windows notifications. Configurable bandwidth limits and Prometheus integration are deferred.
- [ADR 0020](docs/adr/0020-block-transfers.md) approves verified resumable block transfers and downloads bound to an immutable revision. M3 wire details remain pending.

### M0 acceptance — 2026-12-06

- [ADR 0021](docs/adr/0021-storage-and-sync-contracts.md) approves the remaining base contracts. The [M0 design](docs/m0-design.md) records the threat model and recovery state machine. M2 owns operation-level recovery transitions and fault tests. M3 owns wire contracts.
- The recorded Linux container and SQLite WAL and process-exit checks and the Windows WinUI smoke test satisfy the feasibility gate. `dotnet build prototypes/windows-winui/WinUIProbe.csproj --no-restore` also passed with zero warnings and errors.
- CI is configured to build the Linux and WinUI probes. The hosted workflow has no recorded run. Windows 10 22H2 runtime compatibility remains an M6 acceptance requirement.

### M1 acceptance — 2026-12-06

- Implemented the [identity API](docs/m1-identity-api.md), including transactional migration of the existing administrator, invitations, revocable device sessions, TOTP and single-use recovery codes, group and user grants, quota settings, and security audit events. Proxy mode uses verified HTTPS from the proxy to the backend.
- `gofmt -l server` returned no files. The Go Linux amd64 test binary cross-compiled. `docker compose -f deployment/compose.yaml build` passed formatting, vet, all eight Go tests, and the Linux server build.
- An isolated Compose install with a fresh volume verified offline administrator provisioning, CA export, HTTPS health and login, bearer session persistence after restart, and absence of the test credentials in server logs. The retry waited for readiness after restart. The temporary container and volume were removed.
- Actual file authorization and quota checks at publication remain in M2. Interactive web login remains in M5. Proxy mode was configuration-tested. A deployment with a live external reverse proxy was not exercised.

### M2 initial indexing — 2026-12-06

- Added the separate Compose data volume and SQLite schema v4 for indexed revisions, ancestor revisions and the change journal. The [M2 storage contract](docs/m2-storage.md) describes the initial shared-file indexing and read endpoints. The server persists and verifies a BLAKE3 copy under `/system` before committing a revision and its journal entry. Indexing leaves the original working tree intact.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet and all nine Linux tests. The new integration test verified stale revision rejection, cross-resource denial, rollback on a journal failure, rejection of traversal and symlinks, historical reads, persistence through restart, and refusal to serve corrupted retained bytes.
- A fresh isolated Compose run with both temporary volumes passed verified HTTPS health, login and session persistence after restart.
- M2 remains in progress. Client writes, folder operations, quota enforcement, prepared filesystem publication and recovery, automated reconciliation, trash and version cleanup are pending.

### M2 file creation, recovery and history — 2026-12-06

- Implemented create-only publication of shared files with a durable prepared record, a no-replace rename, a verified independent copy, and startup reconciliation. Quota checks include committed usage and pending creations. The [storage contract](docs/m2-storage.md) describes the raw upload limit, historical restore to a free path, and the remaining recovery transitions.
- Added configurable history age and count limits and restartable removal of expired private copies. Active revisions and prepared copies are preserved. Trash references must be integrated before trash operations are enabled.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all ten Linux tests. Tests covered no-replace creation, quota reservation, rollback before publication, replay after publication with an interrupted SQLite commit, quarantine after an ambiguous change, historical restore, and history expiry. A fresh Compose install and restart with temporary volumes passed verified HTTPS and session persistence.
- M2 remains in progress. Updating existing files, deletion to trash, moves including cross-filesystem moves, folder mutations, and automatic external-change reconciliation are pending.

### M2 reconciliation and trash — 2026-12-06

- Added periodic reconciliation for existing indexed shared files. Verified external overwrites create a revision only when the content changes. Confirmed deletions move the indexed revision into trash and append a delete event without modifying the ordinary filesystem. Trash listing and per-server expiry settings support a 30-day default and indefinite retention.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all ten Linux tests. Regression coverage verifies automatic overwrite indexing, a single external deletion event, scoped trash access, and retention independent of history cleanup.
- M2 remains in progress. Client-requested overwrite, delete and move operations, directory mutations, discovery of new external paths, and inotify hints are pending.

### M2 client-requested deletion — 2026-12-06

- Implemented revision-checked shared-file deletion, private staging, original-path trash metadata, and repeatable recovery after interrupted deletion. Expiry removes verified private staged bytes and preserves staged content whose identity or digest cannot be verified.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all ten Linux tests. Deletion coverage includes stale requests, interrupted journal commit, repeated recovery, quota release, and expired staging cleanup on temporary roots.
- M2 remains in progress. Client-requested replacement and moves, directory mutations, discovery of new external paths, and inotify hints are pending.

### M2 client-requested replacement — 2026-12-06

- Implemented revision-checked replacement of shared files with a durable record and an atomic Linux path exchange. Preserved the displaced file, charged growth to the file owner, and added startup recovery for verified exchanges.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all ten Linux tests. Replacement coverage includes stale requests, quota denial, a simulated journal failure after exchange, repeated recovery, historical reads, and preservation of an external edit.
- M2 remains in progress. Moves, directory mutations, discovery of new external paths, and inotify hints are pending.

### M2 shared-file moves — 2026-12-06

- Implemented atomic no-replace moves of indexed regular files within one filesystem, including moves between shared resources. Both resources require write access. Source history and file quota ownership survive the move. Startup recovery verifies both paths and commits the source and destination journal events together.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all eleven Linux tests. Move coverage includes a stale source revision, missing destination permission, an occupied destination, rollback after an injected SQLite failure, and repeatable recovery without duplicate journal entries.
- M2 remains in progress. Cross-filesystem moves, directory mutations, discovery of new external paths, and inotify hints are pending.

### M2 folder creation — 2026-12-06

- Implemented expected-absent folder creation and revision reads. Folder publication uses private staging and a durable recovery record. Directory journal entries and ancestor revision changes commit atomically.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all twelve Linux tests. Added coverage for occupied paths, missing parents, interrupted journal commit, repeated recovery, ancestor revisions, and file-directory collisions.

### M2 external discovery and watcher — 2026-12-06

- Added recursive discovery of new regular files in shared resources, with BLAKE3 verification and retained copies before metadata publication. Inotify hints coalesce and wake the same reconciliation pass. Periodic reconciliation remains active when watches are unavailable.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all thirteen Linux tests. Added coverage for nested close-write hints, duplicate scan suppression, independent retained bytes, and skipping symbolic and hard links.
- Discovery covers shared files and their ancestors. Empty external directories are not indexed. Cross-filesystem moves and recursive directory mutations remain open.

### M2 empty-folder trash and restore — 2026-12-06

- Added revision-checked removal of empty folders and restoration to an absent path. Interrupted deletes recover from the staged inode, use the same trash retention policy, and leave ambiguous staged content untouched.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and all thirteen Linux tests. Folder coverage includes stale ancestor revisions, nonempty-folder rejection, replay after injected journal failure, restore conflicts, and expiry.

### M2 folder reconciliation and listing — 2026-12-06

- Extended reconciliation to empty external folders and retirement of confirmed missing folders after their descendants are reconciled. Added revision-checked pagination for immediate children and manage-scoped manual trash entry removal.
- `docker compose -f deployment/compose.yaml build` passed formatting, vet, and thirteen tests. The final cross-compiled test binary also passed all thirteen tests when executed in a Linux container, including external folder discovery and retirement, stale listing rejection, and manual trash permissions.
- A fresh Compose install and restart with temporary volumes passed verified HTTPS with the folder trash migration and discovery worker enabled.
- M2 remains in progress. Recursive folder mutations, cross-filesystem moves, and personal storage coverage remain pending.

### M2 personal storage — 2026-12-06

- Added owner-only personal resources backed by ordinary files under `/data/users/<account-id>`. Reused the revision, folder, and trash operations with a separate access check. Discovered external personal files count toward the owner's quota.
- The Linux test suite passed all fourteen tests, including isolation from another account with administrator privileges, ordinary-file placement, external discovery, and quota denial.
- M2 remains in progress. Recursive folder mutations, cross-filesystem moves, and transfers between personal and shared resources remain pending.

### M2 recursive folder deletion — 2026-12-06

- Added revision-checked recursive deletion of indexed trees, verified against ordinary and retained bytes. The atomic staging rename is recoverable. File and folder trash records and deletion journal entries commit together. Staging cleanup removes only recorded, verified contents.
- All fourteen Linux tests passed, including stale subtree rejection, preservation of unindexed external files, interrupted journal commit, verified cleanup and revision reads from trash. Full-tree restore and moves remain pending.

### M2 full-tree restore — 2026-12-06

- Recorded recursive trash manifests and pinned their retained file versions. Restored complete archived subtrees into free paths with bound permissions, quota reservation, and one recoverable filesystem publication.
- All fourteen Linux tests passed, including full-tree quota denial, injected journal failure after publication, repeatable recovery of file bytes and empty directories, and no-replace destination conflicts. Recursive tree moves and cross-filesystem moves remain pending.

### M2 same-filesystem tree moves — 2026-12-06

- Implemented revision-checked no-replace directory moves with full tree verification, durable source and destination protection, and independent retained copies. Historical revisions and file ownership survive the move.
- All fourteen Linux tests passed. Tree move regressions cover missing destination permission, stale source revisions, occupied targets, and recovery after an injected journal failure without duplicate publication.

### M2 personal and shared moves — 2026-12-06

- Enabled file and tree moves between personal and shared resources on the same filesystem. Destination personal ownership is charged with a recoverable quota reservation. Both source and destination permissions apply.
- All fourteen Linux tests passed. Added individual and recursive move quota tests, ownership transfer, and a quota reservation check during recovery after a failed journal commit.

### M2 file moves across filesystems — 2026-12-06

- Added recoverable regular-file moves between resource roots on separate Linux filesystems. The destination copy is verified and synced before the original is retired. Recovery verifies file and staging identities before committing both journal events or deleting staged data.
- The Docker build passed formatting, vet, fourteen regular tests and compilation. A separate disposable Linux container with a tmpfs destination passed the cross-filesystem test, including an injected journal failure and repeat recovery.
- M2 remains in progress. Cross-filesystem tree moves and general write support on mounted resource roots remain pending.

### M2 folder moves across filesystems — 2026-12-06

- Added recoverable cross-filesystem moves of complete indexed folder trees. The destination tree is verified and synced before the original is retired. A prepared record protects ambiguous paths and cleanup verifies the recorded tree identity.
- Linux vet and all fifteen tests passed, including a tmpfs destination, preserved empty directories, an injected journal failure, an externally edited source in the partial-move window, and repeat recovery.
- M2 remains in progress. General write support on mounted resource roots remains pending.

### M2 full retained storage — 2026-12-06

- Verified real ENOSPC on an isolated 1 MiB Linux tmpfs. Create and replace returned HTTP 507 without changing working bytes or the journal. Failed external retention preserved the previous revision, and reconciliation committed the external revision once capacity returned.
- All sixteen Linux tests passed in a disposable container with separate mount fixtures for cross-filesystem moves and retained storage exhaustion.

### M2 acceptance — 2026-12-06

- Completed create, replace, delete and restore on resource roots mounted on separate Linux filesystems. Recovery checks the working and staged identities, and retained revisions remain independent under the system root.
- All sixteen Linux tests passed in a disposable container with a distinct resource filesystem and a 1 MiB retained-storage filesystem. The gate covers stale subtree revisions, cross-resource permission denials, traversal and symlink rejection, external overwrite and deletion, real ENOSPC, journal failure during publication, repeat recovery, and retention of live, trash and prepared bytes.

### M3 synchronization reads — 2026-12-06

- Defined the [sync read contract](docs/m3-sync.md) and [OpenAPI document](docs/m3-openapi.yaml). Added authenticated snapshot pagination, ordered resource-scoped replay, protected cursors, and configurable journal expiry.
- Linux vet and all seventeen tests passed, including watermark changes during pagination, resource isolation, replay after the snapshot, expired checkpoint recovery, and authorization changes.
- M3 remains in progress. Mutation idempotency, block transfers, and WebSocket hints remain pending.

### M3 WebSocket hints — 2026-12-06

- Added bearer-authenticated, resource-scoped WebSocket hints. Connections send a hint on connect and after observing new committed entries, recheck access, and close on server shutdown. Clients recover missed updates by replaying their saved journal cursor.
- Linux vet and all eighteen tests passed, including live hints, reconnect and replay, denied cross-origin upgrades, revoked access, and server shutdown.
- M3 remains in progress. Mutation idempotency and block transfers remain pending.

### M3 acceptance — 2026-12-06

- Implemented durable device-scoped block uploads, missing-block resumption, cancellation, per-block and assembled BLAKE3 verification, and revision-bound block downloads. Upload commit and supported metadata mutations store successful idempotency outcomes in the same SQLite transaction as the journal. Both outcome types use the sync retention policy.
- All twenty Linux tests passed, including block upload restart, immutable download resumption after replacement, corrupt block and whole-file rejection, stale revisions, duplicate commits after journal failure, expired outcomes, permission changes, and WebSocket reconnect. The OpenAPI YAML and its local references were checked.

### M4 synchronization state and journal client — 2026-12-06

- Started the WinUI-independent .NET 10 library and MSTest suite. Added SQLite WAL storage for folder-pair identity, journal checkpoints, queued operations and synchronized baselines. Cursor changes and queued work commit together. Operation completion updates its baseline in the same transaction, and stale planners cannot overwrite a newer checkpoint.
- Added the M3 HTTPS snapshot and journal client with explicit snapshot recovery for stale or expired cursors. The test suite checks reopen and restart persistence, rollback, queue ordering, job isolation, wire parsing, and cursor or permission errors.
- M4 remains in progress. Transfer execution, local filesystem scanning and reconciliation, job scheduling, root validation, and conflict resolution remain pending.

### M4 synchronization planning — 2026-12-07

- Added a planner that compares complete local and server observations with synchronized baselines. It applies the four directions, carries expected revisions and local fingerprints into queued work, and separates conflicts from unrelated operations. Existing queued work suppresses replacement planning for overlapping paths. Directory deletion remains conservative when descendants are present.
- Added atomic persistence of converged baselines with the journal cursor and queued operations. All fourteen Windows tests passed, including direction-specific deletion, case collisions, concurrent edits, queue ordering and SQLite reopen.

### M4 scheduling and local scan — 2026-12-07

- Added persistent pause and schedule progress, with interval and daily catch-up anchored to the latest due occurrence. Daily runs occur once per local date. A skipped clock time moves to the first valid minute and an ambiguous time uses its earlier instant. Local and server hints cannot trigger scheduled or manual jobs.
- Added BLAKE3 scanning and a planning pass that prepares the queue from a consistent M3 snapshot. Excluded and unavailable paths protect their subtrees and ancestors against inferred deletion.
- All seventeen Windows tests passed. Queue execution, native root identity, end-to-end two-client tests and interactive conflict resolution remain open.

### M4 transfer client — 2026-12-07

- Implemented M3 block upload retries with the stable queued operation key, and revision-bound download resumption into private staging. The client verifies block and whole-content BLAKE3 hashes and skips verified staged blocks.
- All nineteen Windows tests passed. Transfer tests use a protocol test handler and cover stored upload outcomes, corrupt response rejection and staging reuse.

### M4 root identity and queue execution — 2026-12-07

- Added Windows directory ancestry checks using volume GUID and file identities, with validation at registration and before planning or executing work. The original root identity persists, so a replacement at the same path cannot reuse the job baseline.
- Added a queue runner that retains failed operations and their retry identities while executing unrelated paths. The operation executor supports M3 mutations and transfer orchestration through a rooted local-files interface.
- All twenty-two Windows tests passed. A production rooted local write implementation, conflict resolution, incremental replay integration and two-client acceptance testing remain pending.

### M4 incremental journal replay — 2026-12-07

- Persisted the remote index with its cursor, converged baselines and queued work in one SQLite transaction. Subsequent runs replay committed events. A fresh snapshot repairs an expired cursor or missing historical metadata. Folder deletion refreshes stale ancestor revisions before planning.
- All twenty-three Windows tests passed. Linux Go vet and test binary compilation succeeded. The Docker Engine did not respond during the runtime test attempt.

### M4 Windows local publication — 2026-12-07

- Implemented Windows rooted file reads and download staging. Parent directories are pinned during mutations, the job root identity is rechecked, and verified file objects are renamed without replacement. Replacements and deletions retire the previous content into reserved staging. Empty directory deletion rechecks for content after retirement.
- All twenty-four Windows tests passed, including repeated publication, stale deletion rejection, prior-byte preservation, and an empty-directory round trip. Recovery-copy cleanup and conflict resolution remain open.

### M4 conflict handling — 2026-12-07

- Concurrent regular-file edits in a two-way job preserve the previous local bytes in a stable sibling conflict copy. Publication and copy recovery use the queue operation identifier. An occupied sibling with different content leaves the operation pending.
- Other conflicts persist with the journal checkpoint. Explicit local or server choices stage a conditional operation only for the recorded observation. Case and entry-type conflicts continue to require manual path changes.
- All twenty-five Windows tests passed. End-to-end two-client acceptance and full rename and deletion reconciliation remain open.

### M4 job runner — 2026-12-07

- Connected signal eligibility to planning and execution. A Windows integration test exercises the manual trigger through persisted planning, the M3 wire interface, verified download, and local publication. The server in this test is an in-process HTTP handler.
- All twenty-six Windows tests passed. M4 remains in progress pending the real-server multi-client gate and full rename and deletion reconciliation.

### M4 outbound file renames — 2026-12-07

- A unique and unchanged regular-file rename in a two-way or upload-only job now uses a conditional server move. The queue retains both paths and its stable key across restart, suppresses overlapping work, and records the retired source and new destination together.
- All twenty-eight Windows tests passed. The wire test uses a test HTTP handler and a real Windows filesystem. Incoming rename optimization, folder rename detection and real-server acceptance remain open.

### M4 inbound file renames — 2026-12-07

- A unique and unchanged server-side regular-file rename is applied as a local Windows file-handle rename. The queue retains both paths and the destination revision. Changed source contents or an occupied destination preserve the existing files. A verified destination can acknowledge an interrupted rename on retry.
- All thirty Windows tests passed, including move detection, local edit protection, no-replace publication and retry. Folder rename detection and real-server two-client acceptance remain open.

### M4 directory renames — 2026-12-07

- Recognizes unique matching trees, including empty directories, in eligible directions. A changed, excluded or incomplete tree stays out of automatic directory moves. The durable queue retains the tree manifest and both paths. Outbound moves use the server subtree revision; incoming moves verify the full local tree and publish by Windows file handle without replacing a destination.
- All thirty-three Windows tests passed, including tree detection, unexpected-child rejection, retry and the outbound M3 contract through a test HTTP handler.

### M4 real-server directory move acceptance scenario — 2026-12-07

- Added a Windows acceptance test with independent device sessions, SQLite databases and job roots. It uploads a complete tree, downloads it through another client, then verifies a conditional directory move and preservation of empty folders without a block transfer.
- To enable the RealServer test category, use a disposable loopback HTTPS deployment with a trusted certificate, a shared resource named acceptance, and write grants for both device sessions. Supply PERSONAL_DRIVE_ACCEPTANCE_URL and PERSONAL_DRIVE_ACCEPTANCE_TOKEN_A/B. The scenario creates a uniquely named folder in the disposable resource.
- Thirty-three Windows tests passed and the real-server scenario was skipped. Docker Desktop remained in starting state. The M4 two-client gate remains open.

### M4 recursive deletion reconciliation — 2026-12-07

- Plans recursive deletion only when every surviving descendant matches the synchronized baseline. Unobserved, edited and excluded descendants protect the tree. Backup mode preserves deletions locally. Outbound deletion sends the server subtree revision and an idempotency key. Windows retires a verified local tree into recovery staging, verifies again after retirement, and recognizes a verified retry.
- Thirty-four Windows tests passed. The opt-in real-server scenario was skipped while Docker Desktop remained in starting state.

### M4 automatic signal monitoring — 2026-12-07

- Connected on-change jobs to local notifications and authenticated WSS hints, with debounce, bounded coalescing, reconnect delays and periodic reconciliation. Scheduled jobs receive timer signals only; manual jobs do not start a monitor. Notifications carry no state and the runner still replays durable journal data.
- Thirty-six Windows tests passed and the real-server scenario was skipped. Docker Desktop remained in starting state; its VM API proxy reported timeouts on docker.raw.sock.

### M4 expiring cursor and queue reconciliation — 2026-12-07

- A 410 journal response refreshes the snapshot and holds prior queued server mutations in the same transaction as the new checkpoint. Conflicting, expired or missing outcomes hold the affected path while unrelated operations can continue. A held operation retains its identity until explicitly discarded for replanning; it is never blindly reissued.
- Thirty-six Windows tests passed and the real-server scenario was skipped. Replay coverage verifies that the hold survives reopening SQLite and that an ordinary pending download remains separate.

### M4 isolated acceptance runner — 2026-12-07

- Added a PowerShell runner that provisions a disposable loopback Docker server and distinct device sessions. TLS is verified against the exported fixture CA without modifying system trust. The fixture uses uniquely named containers and volumes.
- The acceptance runner stopped before provisioning because Docker Engine was unavailable. Docker Desktop's normal restart timed out while stopping processes. All thirty-six Windows tests outside the real-server category passed.

### M5 embedded file workspace — 2026-12-07

- Added a bilingual Vue file workspace at /files, served by the Go binary with a locally embedded Vue 3.5.47 runtime and MIT notice. Browser sessions keep bearer credentials in memory. The workspace lists granted resources and supports browsing, paginated listings, upload, download, conditional replacement, dir creation, rename and deletion to trash. The existing administrative status page links to it.
- Node syntax checks, Linux-targeted Go vet and test binary compilation passed. Headless Chrome exercised Russian sign-in, listing, a revision-checked delete and conflict feedback under the embedded content policy with a test HTTP handler. Real-server browser acceptance remains open.

### M5 trash, versions and text preview — 2026-12-07

- Added a resource-authorized version listing for retained files. The browser lists trash and history, downloads historical revisions, and restores a copy to an explicitly absent destination using the existing recovery endpoints. Small text previews render as plain text.
- Linux-targeted Go vet and test binary compilation passed. Headless Chrome with a test HTTP handler verified the trash and history panels and a restore conflict using If-None-Match.

### M5 filename search and folder upload — 2026-12-07

- Added resource-wide filename search using the paginated, consistent M3 snapshot. Added browser directory uploads that create ancestor folders before uploading files, enforce expected-absent conditions and report partial results after a conflict.
- Headless Chrome with a test HTTP handler verified case-insensitive search, nested upload order and expected-absent conditions. The browser directory picker supplies nonempty folder paths; empty folders can be created through the file workspace.

### M5 verified folder downloads — 2026-12-07

- Added bounded ZIP downloads for a selected folder revision. Archives preserve empty folders, reject unsafe member names, and verify BLAKE3 over the bytes included in the archive before sending it. The browser asks for the observed folder revision.
- Linux-targeted Go vet and test binary compilation passed. Headless Chrome with a test HTTP handler verified the revision condition and conflict feedback. Docker Engine was unavailable for running the Linux archive integration test.

### M5 devices and retention settings — 2026-12-07

- Added device session listing and revocation, invitation creation and registration, and editing of version, trash and synchronization retention policies. The existing server authorization remains authoritative.
- Headless Chrome with a test HTTP handler verified device revocation, policy loading and invitation display. JavaScript syntax checks passed.

### M5 revision-bound public links — 2026-12-07

- Added public file and folder links with random bearer tokens stored as digests, optional passwords and expiry, anonymous downloads, and creator revocation. Links require manage access when issued and while used. A file revision or folder subtree change makes its existing link unavailable. Passwords are submitted in the request body and checked under a separate rate limiter.
- Added browser link creation, listing and revocation, and an isolated anonymous download form. Chrome with a test HTTP handler verified revision-checked creation and credential-free access from the share page. Linux-targeted Go vet and test binary compilation passed.
- Fixed the C# upload and move outcome contract to read the server's blake3 field. Thirty-six Windows tests passed and the real-server scenario was skipped.

### M5 media previews — 2026-12-07

- Added bounded, revision-specific previews for raster images and supported video formats, plus sandboxed PDF viewing where the browser supports it. Temporary object URLs are revoked when preview panels close or change.
- JavaScript syntax checks passed. Headless Chrome rendered a protected PNG from a test HTTP handler under the blob-only media policy. Video and PDF rendering on a real server remain unverified.
