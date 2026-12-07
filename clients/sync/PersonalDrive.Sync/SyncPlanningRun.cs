namespace PersonalDrive.Sync;

public sealed class SyncPlanningRun(SqliteSyncState state, SyncJournalClient server, ILocalSyncScanner scanner,
    SyncRootValidator roots)
{
    public async Task<SyncPlan?> PrepareAsync(JobIdentity job, SyncDirection direction, bool caseSensitivePaths,
        Func<string, bool> excluded, CancellationToken cancellationToken = default)
    {
        state.RegisterValidatedJob(job, roots);
        var checkpoint = state.ReadCheckpoint(job.Id);
        var local = await scanner.ScanAsync(job.LocalRoot, excluded, cancellationToken).ConfigureAwait(false);
        var remote = new List<SnapshotEntry>();
        string? cursor = null;
        SnapshotPage page;
        do
        {
            page = await server.ReadSnapshotPageAsync(job.Resource, cursor, cancellationToken: cancellationToken)
                .ConfigureAwait(false);
            remote.AddRange(page.Entries);
            cursor = page.Next;
        } while (cursor is not null);

        if (job.RemoteRoot.Length > 0)
        {
            if (!remote.Any(entry => entry.Directory && entry.Path == job.RemoteRoot))
                throw new IOException("The remote synchronization root is unavailable.");
            var prefix = job.RemoteRoot + "/";
            remote = remote.Where(entry => entry.Path.StartsWith(prefix, StringComparison.Ordinal))
                .Select(entry => entry with { Path = entry.Path[prefix.Length..] }).ToList();
        }

        // A bounded queue read would hide already pending paths from the planner.
        var plan = SyncPlanner.Plan(direction, local.Entries, remote, state.ReadBaselines(job.Id),
            state.ReadQueue(job.Id, int.MaxValue), caseSensitivePaths, local.Unavailable, excluded);
        cancellationToken.ThrowIfCancellationRequested();
        state.RegisterValidatedJob(job, roots);
        return state.TryQueueBatch(job.Id, checkpoint, page.JournalCursor, plan.Operations, plan.Converged) ? plan : null;
    }
}
