# ADR 0005 — Windows notification area and sign-in startup

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Expose a notification-area icon while the client is running. Its Open command shows the existing window. Its Exit command stops synchronization and closes the application under [ADR 0004](0004-windows-single-process.md).

Provide a per-user setting to start Personal Drive at Windows sign-in. New installations default to disabled. The setting can be enabled and disabled from the client. The registration mechanism depends on the installer decision.

## Verification

At M6, verify that closing the window leaves the icon and synchronization active, Open reuses the running instance, and Exit removes the icon and stops synchronization. Verify that a fresh install does not start at sign-in by default and that enabling and then disabling the setting takes effect at the next sign-in.
