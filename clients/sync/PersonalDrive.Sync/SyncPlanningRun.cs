namespace PersonalDrive.Sync;

public sealed class SyncPlanningRun(SqliteSyncState state, SyncJournalClient server, ILocalSyncScanner scanner,
    SyncRootValidator roots)
{
    public async Task<SyncPlan?> PrepareAsync(JobIdentity job, SyncDirection direction, bool caseSensitivePaths,
        Func<string, bool> excluded, CancellationToken cancellationToken = default)
    {
        bool IsExcluded(string path) => LocalSyncScanner.IsReserved(path) || excluded(path);
        state.RegisterValidatedJob(job, roots);
        var checkpoint = state.ReadCheckpoint(job.Id);
        var local = await scanner.ScanAsync(job.LocalRoot, IsExcluded, cancellationToken).ConfigureAwait(false);
        var known = state.ReadRemoteCache(job.Id, checkpoint);
        var replay = known is not null && checkpoint.JournalCursor is { } saved
            ? await ReplayAsync(job.Resource, known, saved, cancellationToken).ConfigureAwait(false)
            : (View: null, Expired: false);
        var view = replay.View ?? await ReadSnapshotAsync(job.Resource, cancellationToken).ConfigureAwait(false);
        var remote = RelativeEntries(job, view.Entries);
        var pending = state.ReadQueue(job.Id, int.MaxValue);
        var baselines = state.ReadBaselines(job.Id);
        var pathComparer = caseSensitivePaths ? StringComparer.Ordinal : StringComparer.OrdinalIgnoreCase;
        var localPaths = local.Entries.Select(entry => entry.Path).ToHashSet(pathComparer);
        if (direction is SyncDirection.TwoWay or SyncDirection.UploadOnly &&
            remote.Any(entry => entry.RevisionStale && !localPaths.Contains(entry.Path)))
        {
            view = await ReadSnapshotAsync(job.Resource, cancellationToken).ConfigureAwait(false);
            remote = RelativeEntries(job, view.Entries);
        }
        var plan = SyncPlanner.Plan(direction, local.Entries, remote, baselines, pending, caseSensitivePaths, local.Unavailable, IsExcluded);
        var staleDirectories = remote.Where(entry => entry.RevisionStale).Select(entry => entry.Path).ToHashSet(StringComparer.Ordinal);
        if (plan.Operations.Any(operation => operation.Kind == SyncOperationKind.DeleteRemoteDirectory &&
            staleDirectories.Contains(operation.Path)))
        {
            view = await ReadSnapshotAsync(job.Resource, cancellationToken).ConfigureAwait(false);
            plan = SyncPlanner.Plan(direction, local.Entries, RelativeEntries(job, view.Entries), baselines,
                pending, caseSensitivePaths, local.Unavailable, IsExcluded);
        }
        cancellationToken.ThrowIfCancellationRequested();
        state.RegisterValidatedJob(job, roots);
        var review = replay.Expired
            ? pending.Where(operation => operation.Kind is SyncOperationKind.Upload or SyncOperationKind.DeleteRemote or
                SyncOperationKind.CreateRemoteDirectory or SyncOperationKind.DeleteRemoteDirectory or
                SyncOperationKind.MoveRemote or SyncOperationKind.MoveRemoteDirectory).Select(operation => operation.Id).ToArray()
            : null;
        return state.TrySavePlanningBatch(job.Id, checkpoint, view.Cursor, plan.Operations, plan.Converged, view.Entries, plan.Conflicts, review)
            ? plan : null;
    }

    private async Task<RemoteView> ReadSnapshotAsync(string resource, CancellationToken token)
    {
        var remote = new List<SnapshotEntry>();
        string? cursor = null;
        SnapshotPage page;
        do
        {
            page = await server.ReadSnapshotPageAsync(resource, cursor, cancellationToken: token)
                .ConfigureAwait(false);
            remote.AddRange(page.Entries);
            cursor = page.Next;
        } while (cursor is not null);
        return new(remote, page.JournalCursor!);
    }

    private async Task<(RemoteView? View, bool Expired)> ReplayAsync(string resource, IReadOnlyList<SnapshotEntry> known, string cursor,
        CancellationToken token)
    {
        var remote = known.ToDictionary(entry => entry.Path, StringComparer.Ordinal);
        try
        {
            JournalPage page;
            do
            {
                page = await server.ReadJournalPageAsync(resource, cursor, cancellationToken: token).ConfigureAwait(false);
                foreach (var entry in page.Entries)
                {
                    if (entry.Kind == "delete")
                        remote.Remove(entry.Path);
                    else
                    {
                        if (!entry.Directory && entry.Digest is null)
                            return (null, false);
                        remote[entry.Path] = new(entry.Path, entry.Revision, entry.Directory, entry.Digest, entry.Size);
                    }
                    for (var separator = entry.Path.LastIndexOf('/'); separator > 0; separator = entry.Path.LastIndexOf('/', separator - 1))
                    {
                        var parent = entry.Path[..separator];
                        if (remote.TryGetValue(parent, out var previous) && previous.Directory)
                            remote[parent] = previous with { RevisionStale = true };
                    }
                }
                cursor = page.Next;
            } while (page.HasMore);
        }
        catch (SyncReadException error) when (error.RequiresNewSnapshot)
        {
            return (null, error.StatusCode == System.Net.HttpStatusCode.Gone);
        }
        return (new(remote.Values.ToArray(), cursor), false);
    }

    private static IReadOnlyList<SnapshotEntry> RelativeEntries(JobIdentity job, IReadOnlyList<SnapshotEntry> remote)
    {
        if (job.RemoteRoot.Length == 0)
            return remote;
        if (!remote.Any(entry => entry.Directory && entry.Path == job.RemoteRoot))
            throw new IOException("The remote synchronization root is unavailable.");
        var prefix = job.RemoteRoot + "/";
        return remote.Where(entry => entry.Path.StartsWith(prefix, StringComparison.Ordinal))
            .Select(entry => entry with { Path = entry.Path[prefix.Length..] }).ToArray();
    }

    private sealed record RemoteView(IReadOnlyList<SnapshotEntry> Entries, string Cursor);
}
