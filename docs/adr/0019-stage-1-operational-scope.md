# ADR 0019 — Stage 1 monitoring, bandwidth controls, and notifications

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Stage 1 exposes server health through `/healthz` and uses local logs for diagnostics. Prometheus integration and configurable bandwidth limits are deferred. Protocol resource and concurrency bounds still apply.

The Windows client notifies users about conflicts and errors that require action. Successful individual transfers do not generate notifications.

## Verification

Verify health reporting and useful local diagnostics without secret leakage. On Windows, verify notifications for actionable conflicts and errors and verify that normal successful transfers are silent.
