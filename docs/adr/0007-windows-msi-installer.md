# ADR 0007 — MSI installer for Windows Stage 1

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Distribute the Stage 1 Windows client as an MSI installer. An EXE installer is deferred as an additional distribution format. Select installer tooling and the sign-in registration mechanism during implementation.

## Verification

Verify installation, upgrade, and uninstall with the MSI on Windows 10 22H2 and Windows 11. Verify that upgrading preserves client settings and that a fresh installation leaves sign-in startup disabled.
