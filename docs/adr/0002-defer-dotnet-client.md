# ADR 0002 — Defer the .NET Windows client

- Status: Superseded by [ADR 0003](0003-windows-client-winui.md)
- Date: 2026-12-01
- Approved by: Project owner in the implementation discussion

## Decision

Defer the .NET and WinUI client. Prioritize the Linux Go server, the web client in a standalone browser, and Windows synchronization through a native Go process. WinUI is removed from the current M0 feasibility gate.

## Consequences

Windows retains local filesystem access and independent background synchronization. The browser remains the server file and administration client. The Windows job management interface, startup model, and installer remain design work. ADR 0001 is a proposal for those details.
