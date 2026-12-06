# ADR 0013 — Disallow overlapping local sync roots

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

On one device, reject configured jobs whose local roots resolve to the same directory or whose roots are ancestors or descendants of one another. Apply the rule when creating or editing a job, regardless of synchronization direction or trigger. Check resolved directory identity and ancestry so aliases do not bypass the rule. Sibling directories can be separate job roots.

Validate the rule before starting or resuming a job if its root resolution has changed. If the client cannot establish that the roots are disjoint, keep the affected job inactive and explain the problem. The Windows-specific root resolution mechanism remains part of M4 and M6 implementation.

## Verification

Exercise equal roots, nesting in both directions, aliases permitted by platform policy, case variants on a case-insensitive directory, and sibling roots. Verify that a root changed outside the client cannot activate overlapping jobs on restart.
