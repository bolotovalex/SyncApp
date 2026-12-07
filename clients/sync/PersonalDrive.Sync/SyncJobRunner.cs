namespace PersonalDrive.Sync;

public sealed record JobRunResult(SyncPlan Plan, QueueRunResult Queue);

public sealed class SyncJobRunner(JobScheduler scheduler, SyncPlanningRun planning, SyncQueueRunner queue)
{
    public async Task<JobRunResult?> TryRunAsync(JobIdentity job, SyncDirection direction, JobSchedule schedule,
        DateTimeOffset enabledAt, RunSignal signal, bool caseSensitivePaths, Func<string, bool> excluded,
        CancellationToken cancellationToken = default)
    {
        JobRunResult? result = null;
        await scheduler.TryRunAsync(job.Id, schedule, enabledAt, signal, async token =>
        {
            var plan = await planning.PrepareAsync(job, direction, caseSensitivePaths, excluded, token).ConfigureAwait(false)
                ?? throw new IOException("The job changed during planning. Retry with its current checkpoint.");
            var execution = await queue.RunAsync(job, caseSensitivePaths, token).ConfigureAwait(false);
            result = new(plan, execution);
        }, cancellationToken).ConfigureAwait(false);
        return result;
    }
}
