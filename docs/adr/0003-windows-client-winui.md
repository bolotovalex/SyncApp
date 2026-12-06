# ADR 0003 — Native Windows client in C# and WinUI 3

- Status: Accepted
- Date: 2026-12-05
- Approved by: Project owner in the architecture discussion
- Supersedes: [ADR 0002](0002-defer-dotnet-client.md)

## Decision

Implement the Windows client in C# on .NET with a native WinUI 3 desktop interface. The Windows client and its background synchronization run without a Go component. Closing the window must allow synchronization to continue.

The Linux server continues to use Go and SQLite WAL. The standalone web client remains part of Stage 1. Windows synchronization uses the server protocol defined in M3.

## Synchronization engine

[ADR 0008](0008-csharp-sync-engine.md) defines the Stage 1 engine as a C# library and defers Android code reuse to M8.

## Verification

At M0, build and run a WinUI window on Windows, select a local folder, and verify background work after closing the window. [ADR 0004](0004-windows-single-process.md) defines the process model. At M6, verify the installer, sign-in startup, restart recovery, and synchronization between two Windows devices.
