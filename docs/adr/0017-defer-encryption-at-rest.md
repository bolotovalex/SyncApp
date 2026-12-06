# ADR 0017 — Defer encryption at rest

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Stage 1 deploys with ordinary file storage. Encryption at rest, encrypted host volumes as a deployment requirement, and application-managed storage keys are deferred. Server and client connections continue to require HTTPS with certificate verification.
