# ADR 0004 — Single-process Windows client

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

Run one Personal Drive process per signed-in Windows user. The WinUI window and the synchronization engine share that process. Closing the window hides it while synchronization continues. The explicit Exit command stops synchronization and closes the application. Users must be able to reopen the window while the process is active.

## Consequences

The client needs no IPC between its interface and synchronization engine. A process crash interrupts both. The client must recover the persistent queue on restart. [ADR 0008](0008-csharp-sync-engine.md) defines the engine library. The startup registration mechanism remains open.

## Verification

The M0 WinUI probe verified that the process can perform work while its window is hidden. At M6, verify one instance per user, reopen after close, continued synchronization with the window hidden, explicit exit, and restart recovery.
