namespace PersonalDrive.Sync;

public interface ISyncOperationExecutor
{
    Task<FileBaseline> ExecuteAsync(JobIdentity job, QueuedOperation operation, CancellationToken cancellationToken);
}

public sealed record DeferredOperation(QueuedOperation Operation, Exception Error);

public sealed record QueueRunResult(int Completed, IReadOnlyList<DeferredOperation> Deferred);

public sealed class SyncQueueRunner(SqliteSyncState state, SyncRootValidator roots, ISyncOperationExecutor executor)
{
    public async Task<QueueRunResult> RunAsync(JobIdentity job, bool caseSensitivePaths,
        CancellationToken cancellationToken = default)
    {
        state.RegisterValidatedJob(job, roots);
        var comparison = caseSensitivePaths ? StringComparison.Ordinal : StringComparison.OrdinalIgnoreCase;
        var deferred = new List<DeferredOperation>();
        var completed = 0;
        foreach (var operation in state.ReadQueue(job.Id, int.MaxValue))
        {
            cancellationToken.ThrowIfCancellationRequested();
            if (state.ReadScheduleProgress(job.Id).Paused)
                break;
            if (deferred.Any(item => Paths(item.Operation).Any(left =>
                Paths(operation).Any(right => Overlaps(left, right, comparison)))))
                continue;
            if (operation.NeedsReview)
            {
                deferred.Add(new(operation, new SyncReconciliationRequiredException("The recorded operation requires reconciliation before it can be repeated.")));
                continue;
            }
            var boundJob = job with { ExpectedLocalIdentity = state.RegisterValidatedJob(job, roots) };
            FileBaseline baseline;
            try
            {
                baseline = await executor.ExecuteAsync(boundJob, operation, cancellationToken).ConfigureAwait(false);
            }
            catch (Exception error) when (error is IOException or InvalidDataException or UnauthorizedAccessException or HttpRequestException)
            {
                if (error is SyncReadException { StatusCode: System.Net.HttpStatusCode.Conflict or
                    System.Net.HttpStatusCode.Gone or System.Net.HttpStatusCode.NotFound })
                    state.HoldOperation(job.Id, operation.Id);
                deferred.Add(new(operation, error));
                if (error is HttpRequestException { StatusCode: System.Net.HttpStatusCode.Unauthorized or System.Net.HttpStatusCode.Forbidden })
                    break;
                continue;
            }
            if (!string.Equals(baseline.Path, operation.DestinationPath ?? operation.Path, StringComparison.Ordinal))
                throw new InvalidOperationException("The operation executor returned a baseline for a different path.");
            if (state.TryComplete(job.Id, operation.Id, baseline, operation.DestinationPath is null ? null : operation.Path,
                retiredTree: operation.TreeManifest is not null))
                completed++;
        }
        return new(completed, deferred);
    }

    private static IEnumerable<string> Paths(QueuedOperation operation)
    {
        yield return operation.Path;
        if (operation.DestinationPath is { } destination)
            yield return destination;
    }

    private static bool Overlaps(string left, string right, StringComparison comparison) =>
        string.Equals(left, right, comparison) || left.StartsWith(right + "/", comparison) || right.StartsWith(left + "/", comparison);
}
