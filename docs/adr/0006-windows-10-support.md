# ADR 0006 — Windows 10 support in Stage 1

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

The Stage 1 Windows client must support Windows 10 22H2 and Windows 11. Windows 10 22H2 is the minimum supported Windows release. The selected .NET and Windows App SDK versions and the installer must support that baseline.

## Verification

Run the M6 installation and client lifecycle tests on Windows 10 22H2 and on Windows 11. Include first launch, notification-area commands, opt-in sign-in startup, background synchronization with the window hidden, and restart recovery.
