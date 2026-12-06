# ADR 0008 — C# synchronization engine for Stage 1

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Implement the M4 synchronization engine as a C# library with an independent test suite. The library depends on the M3 server protocol and exposes its sync operations independently of the WinUI interface. The Windows application hosts the library in its process under [ADR 0004](0004-windows-single-process.md). Keep Windows-specific filesystem and lifecycle integration behind interfaces where required by M4.

Decide at M8 whether Android reuses this library or implements the protocol independently. Both clients must interoperate through the same server protocol.
