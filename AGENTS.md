# Personal Drive — repository instructions

Read PROJECT_SPEC.md and IMPLEMENTATION_PLAN.md before modifying code. Work on the earliest unfinished milestone requested by the user. Do not start later milestones automatically. Treat unresolved decisions as design questions, not permission to silently choose defaults. Record approved decisions in docs/adr/.

## Non-negotiable rules
- Linux server, one Docker container, Go, SQLite WAL; no mandatory external services.
- Native Windows first, Android second; Linux and macOS clients deferred. No embedded web UI in native clients.
- Server enforces permissions and atomic revision preconditions; only sync clients resolve conflicts. Never silently overwrite concurrent edits.
- Keep ordinary user files on disk. Preserve deleted content for 30 days by default. No mass-deletion confirmation mechanism.
- Four sync directions and three independent triggers. WebSocket is a hint; durable journal is authoritative.
- Never bypass TLS verification, path containment, authorization, integrity checks or crash recovery to make tests pass.
- English code, comments, documentation and configuration; Russian and English UI. MIT license; no telemetry.

## Workflow
Inspect existing code and tests first. Make small coherent changes; preserve unrelated work. Define API contracts before cross-component changes. Add migrations and regression tests with behavior changes. Never claim tests passed unless executed. Report commands, results, remaining risks and platform limitations. Do not commit secrets or generated binaries. Do not run destructive operations against real user storage. Use temporary test roots.

Use the relevant skill in `.agents/skills/` for server, sync, web, Windows, Android, security or release work. Keep shared invariants here rather than duplicating them in code. Run applicable formatting, lint, unit and integration tests. Update milestone status only when acceptance criteria have evidence. If a required platform or toolchain is unavailable, report the blocker and leave the milestone incomplete.
