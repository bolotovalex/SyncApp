# ADR 0016 — Client synchronization schedules

- Status: Accepted
- Date: 2026-12-06
- Approved by: Project owner in the architecture discussion

## Decision

A scheduled job runs at a configured interval in minutes or once daily at a configured local time on the device. When the client is available again, coalesce missed scheduled occurrences into one catch-up run. Respect the job's pause state. Sync Now remains available in every trigger mode.

File change events and server hints do not trigger transfers outside an eligible run in scheduled or manual mode. M4 defines how schedule state survives restart and how daily times behave across local clock and time zone changes.

## Verification

Verify both schedule types, catch-up after multiple missed occurrences, pause and resume, and explicit Sync Now. Verify that file events and server hints alone do not start scheduled or manual jobs.
