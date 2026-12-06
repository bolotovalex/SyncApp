# ADR 0020 — Verified, resumable block transfers

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Use a versioned manifest containing ordered block lengths and BLAKE3 digests, total size, and a whole-file BLAKE3 digest. Resume an upload by querying its missing blocks and sending those blocks. Verify block integrity at receipt and verify the assembled file before publication. Check authorization and the expected revision at commit. A stale revision yields HTTP 409.

Bind a download to an immutable file revision. A resumed download must use the same revision or start again against a newly selected one. Scope block reuse to authorized data.

M3 defines supported block sizes, wire formats, transfer expiry and cancellation, and bounds on resources and optional compression.

## Verification

Interrupt and resume uploads and downloads. Verify that corrupted blocks and mismatched assembled files do not publish. Exercise stale revisions, duplicate commits, and a download resumed after the current revision changes.
