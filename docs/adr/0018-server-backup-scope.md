# ADR 0018 — Offline server backups in Stage 1

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Document an administrator-operated backup and restore procedure. Stop the server cleanly and suspend external writes before copying both `/data` and `/system` as one backup set. Document preserving filesystem permissions and keeping the deployment configuration needed for recovery. Restore both roots from the same backup before starting the server.

Built-in scheduling and export to external storage are deferred. Trash, version history, and the client backup synchronization direction remain separate features.

## Verification

At M7, restore a backup into fresh temporary roots. Verify TLS trust, server identity, access to user files and retained versions, and restart persistence.
