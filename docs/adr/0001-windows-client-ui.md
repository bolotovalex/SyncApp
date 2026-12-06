# ADR 0001 — Windows client interface for the first release

- Status: Closed in favor of [ADR 0003](0003-windows-client-winui.md)
- Date: 2026-12-01
- Approved by: Pending

## Context

M0 currently requires a WinUI 3 and Go IPC prototype. The Docker-built Go and .NET console probes have verified a same-user pipe round trip on Windows. The WinUI build and cross-user denial checks are still open. The server and portable engine have no dependency on WinUI.

## Proposed decision

Move WinUI 3 out of the first release. Run the Go sync agent under the signed-in Windows user's account and start it automatically at sign-in. Use a local CLI over per-user IPC for server trust, folder selection, jobs, pause and resume, manual sync, conflicts, and diagnostics. Serve the file manager and administration interface from the Linux server for use in the user's browser.

## Alternatives and consequences

A system-wide Windows service could run before sign-in. It would require explicit handling of per-user credentials, filesystem permissions, and profiles. A browser interface served by the Windows agent would add a local HTTP endpoint and a browser security boundary. The proposed CLI keeps local permissions aligned with the user's account. Sync starts at sign-in.

If approved, revise the M0 gate to check Windows agent and local IPC feasibility. Revise M6 and the Stage 1 acceptance criteria to cover the installer, agent lifecycle, and CLI workflows. Keep requirements for verified server identity, offline operation, all sync directions and triggers, permissions, and recovery.

## Verification

Run the Docker-built agent and CLI on real Windows. Verify same-user operation, cross-user denial, trusted server onboarding, sign-in startup, restart recovery, and synchronization while the browser is closed. Retain the existing two-device and Obsidian acceptance checks.
