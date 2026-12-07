namespace PersonalDrive.Sync;

public enum SyncDirection { TwoWay, UploadOnly, DownloadOnly, Backup }

public enum SyncConflictKind { ConcurrentChange, PathCollision, EntryTypeChanged, NonEmptyDirectory }

public enum ConflictChoice { Local, Server }

public sealed record LocalSyncEntry(string Path, bool Directory, string Fingerprint);

public sealed record SyncConflict(string Path, SyncConflictKind Kind, LocalSyncEntry? Local, SnapshotEntry? Remote);

public sealed record SyncPlan(
    IReadOnlyList<QueuedOperation> Operations,
    IReadOnlyList<FileBaseline> Converged,
    IReadOnlyList<SyncConflict> Conflicts);

public static class SyncPlanner
{
    internal static QueuedOperation Choose(SyncConflict conflict, ConflictChoice choice)
    {
        if (conflict.Kind != SyncConflictKind.ConcurrentChange ||
            conflict.Local is { Directory: true } || conflict.Remote is { Directory: true })
            throw new InvalidOperationException("This conflict requires a manual filesystem change before it can synchronize.");
        var kind = choice switch
        {
            ConflictChoice.Local when conflict.Local is null => SyncOperationKind.DeleteRemote,
            ConflictChoice.Local => SyncOperationKind.Upload,
            ConflictChoice.Server when conflict.Remote is null => SyncOperationKind.DeleteLocal,
            ConflictChoice.Server => SyncOperationKind.Download,
            _ => throw new ArgumentOutOfRangeException(nameof(choice)),
        };
        return new(Guid.NewGuid(), kind, conflict.Path, conflict.Remote?.Revision, conflict.Local?.Fingerprint);
    }

    public static SyncPlan Plan(SyncDirection direction, IReadOnlyList<LocalSyncEntry> local,
        IReadOnlyList<SnapshotEntry> remote, IReadOnlyList<FileBaseline> baselines,
        IReadOnlyList<QueuedOperation> pending, bool caseSensitivePaths, IReadOnlyList<string>? unavailable = null,
        Func<string, bool>? excluded = null)
    {
        if (!Enum.IsDefined(direction))
            throw new ArgumentOutOfRangeException(nameof(direction));
        var comparer = caseSensitivePaths ? StringComparer.Ordinal : StringComparer.OrdinalIgnoreCase;
        var localByPath = local.ToLookup(entry => entry.Path, comparer);
        var remoteByPath = remote.ToLookup(entry => entry.Path, comparer);
        var priorByPath = baselines.ToLookup(entry => entry.Path, comparer);
        var paths = local.Select(entry => entry.Path).Concat(remote.Select(entry => entry.Path))
            .Concat(baselines.Select(entry => entry.Path)).Distinct(comparer)
            .OrderBy(path => path.Count(character => character == '/')).ThenBy(path => path, StringComparer.Ordinal);
        var operations = new List<QueuedOperation>();
        var converged = new List<FileBaseline>();
        var conflicts = new List<SyncConflict>();
        var blocked = new HashSet<string>(comparer);
        var pendingPaths = pending.SelectMany(operation => operation.DestinationPath is { } destination
            ? new[] { operation.Path, destination } : new[] { operation.Path }).ToHashSet(comparer);
        var pendingParents = Parents(pendingPaths, comparer);
        var unavailablePaths = (unavailable ?? []).ToHashSet(comparer);
        if (excluded is not null)
            unavailablePaths.UnionWith(paths.Where(excluded));
        var unavailableParents = Parents(unavailablePaths, comparer);
        var directoryMoves = DirectoryMovePlanner.Find(direction, local, remote, baselines,
            unavailablePaths.Concat(pendingPaths), comparer);
        var movedPaths = directoryMoves.SelectMany(move => new[] { move.Path, move.DestinationPath! }).ToHashSet(comparer);
        var localParents = Parents(localByPath.Select(group => group.Key), comparer);
        var remoteParents = Parents(remoteByPath.Select(group => group.Key), comparer);
        foreach (var path in paths)
        {
            if (HasAncestor(path, blocked) || HasAncestor(path, movedPaths) || HasAncestor(path, pendingPaths) || pendingParents.Contains(path) ||
                HasAncestor(path, unavailablePaths) || unavailableParents.Contains(path))
                continue;

            var left = localByPath[path].FirstOrDefault();
            var right = remoteByPath[path].FirstOrDefault();
            var prior = priorByPath[path].FirstOrDefault();
            var spellings = localByPath[path].Select(entry => entry.Path).Concat(remoteByPath[path].Select(entry => entry.Path))
                .Concat(priorByPath[path].Select(entry => entry.Path));
            if (localByPath[path].Count() > 1 || remoteByPath[path].Count() > 1 ||
                spellings.Distinct(StringComparer.Ordinal).Skip(1).Any())
            {
                conflicts.Add(new(path, SyncConflictKind.PathCollision, left, right));
                blocked.Add(path);
                continue;
            }

            if (left is not null && right is not null && left.Directory != right.Directory)
            {
                conflicts.Add(new(path, SyncConflictKind.EntryTypeChanged, left, right));
                blocked.Add(path);
                continue;
            }
            if (SameContents(left, right))
            {
                var baseline = new FileBaseline(path, left?.Fingerprint, right?.Revision);
                if (prior != baseline)
                    converged.Add(baseline);
                continue;
            }

            var localChanged = left?.Fingerprint != prior?.LocalFingerprint;
            var remoteChanged = right?.Revision != prior?.RemoteRevision;
            var send = localChanged && direction != SyncDirection.DownloadOnly &&
                (left is not null || direction != SyncDirection.Backup);
            var receive = remoteChanged && direction is SyncDirection.TwoWay or SyncDirection.DownloadOnly;
            if (!send && !receive)
                continue;
            if (localChanged && remoteChanged)
            {
                if (direction == SyncDirection.TwoWay && left is { Directory: false } && right is { Directory: false })
                {
                    operations.Add(new(Guid.NewGuid(), SyncOperationKind.KeepBothDownload, path, right.Revision, left.Fingerprint));
                    continue;
                }
                conflicts.Add(new(path, SyncConflictKind.ConcurrentChange, left, right));
                blocked.Add(path);
                continue;
            }
            var deletion = send ? left is null : right is null;
            if (deletion && (send ? right?.Directory : left?.Directory) == true &&
                (send ? remoteParents : localParents).Contains(path))
            {
                conflicts.Add(new(path, SyncConflictKind.NonEmptyDirectory, left, right));
                blocked.Add(path);
                continue;
            }

            var kind = (send, left, right) switch
            {
                (true, null, { Directory: true }) => SyncOperationKind.DeleteRemoteDirectory,
                (true, null, _) => SyncOperationKind.DeleteRemote,
                (true, { Directory: true }, _) => SyncOperationKind.CreateRemoteDirectory,
                (true, _, _) => SyncOperationKind.Upload,
                (false, { Directory: true }, null) => SyncOperationKind.DeleteLocalDirectory,
                (false, _, null) => SyncOperationKind.DeleteLocal,
                (false, _, { Directory: true }) => SyncOperationKind.CreateLocalDirectory,
                _ => SyncOperationKind.Download,
            };
            operations.Add(new(Guid.NewGuid(), kind, path, right?.Revision, left?.Fingerprint));
        }
        return new(directoryMoves.Concat(PairFileMoves(operations, localByPath, remoteByPath, priorByPath, local, remote)).ToArray(),
            converged, conflicts);
    }

    private static IReadOnlyList<QueuedOperation> PairFileMoves(List<QueuedOperation> operations,
        ILookup<string, LocalSyncEntry> localByPath,
        ILookup<string, SnapshotEntry> remoteByPath, ILookup<string, FileBaseline> priorByPath,
        IReadOnlyList<LocalSyncEntry> local, IReadOnlyList<SnapshotEntry> remote)
    {
        var removals = operations.Where(operation => operation.Kind == SyncOperationKind.DeleteRemote)
            .Select(operation => (Operation: operation, Digest: remoteByPath[operation.Path].Single().Digest))
            .Where(item => item.Digest is not null &&
                priorByPath[item.Operation.Path].SingleOrDefault()?.LocalFingerprint == item.Digest)
            .Select(item => (item.Operation, Digest: item.Digest!))
            .ToLookup(item => item.Digest, StringComparer.Ordinal);
        var uploads = operations.Where(operation => operation.Kind == SyncOperationKind.Upload && operation.RemoteRevision is null &&
                operation.LocalFingerprint is not null && priorByPath[operation.Path].SingleOrDefault()?.LocalFingerprint is null)
            .Select(operation => (Operation: operation, Digest: operation.LocalFingerprint!));
        var localRemovals = operations.Where(operation => operation.Kind == SyncOperationKind.DeleteLocal &&
                operation.LocalFingerprint is not null &&
                priorByPath[operation.Path].SingleOrDefault()?.LocalFingerprint == operation.LocalFingerprint)
            .Select(operation => (Operation: operation, Digest: localByPath[operation.Path].Single().Fingerprint))
            .ToLookup(item => item.Digest, StringComparer.Ordinal);
        var downloads = operations.Where(operation => operation.Kind == SyncOperationKind.Download &&
                operation.LocalFingerprint is null && priorByPath[operation.Path].SingleOrDefault()?.RemoteRevision is null)
            .Select(operation => (Operation: operation, Digest: remoteByPath[operation.Path].Single().Digest))
            .Where(item => item.Digest is not null)
            .Select(item => (item.Operation, Digest: item.Digest!));
        var localCounts = local.Where(entry => !entry.Directory).ToLookup(entry => entry.Fingerprint, StringComparer.Ordinal);
        var remoteCounts = remote.Where(entry => !entry.Directory && entry.Digest is not null)
            .ToLookup(entry => entry.Digest!, StringComparer.Ordinal);
        var removed = new HashSet<Guid>();
        var replacements = new Dictionary<Guid, QueuedOperation>();
        Pair(uploads, removals, SyncOperationKind.MoveRemote);
        Pair(downloads, localRemovals, SyncOperationKind.MoveLocal);
        return operations.Where(operation => !removed.Contains(operation.Id))
            .Select(operation => replacements.GetValueOrDefault(operation.Id, operation)).ToArray();

        void Pair(IEnumerable<(QueuedOperation Operation, string Digest)> additions,
            ILookup<string, (QueuedOperation Operation, string Digest)> sources, SyncOperationKind kind)
        {
            foreach (var group in additions.ToLookup(item => item.Digest, StringComparer.Ordinal))
            {
                if (group.Count() != 1 || sources[group.Key].Count() != 1 ||
                    localCounts[group.Key].Count() != 1 || remoteCounts[group.Key].Count() != 1)
                    continue;
                var source = sources[group.Key].Single().Operation;
                var destination = group.Single().Operation;
                removed.Add(source.Id);
                replacements.Add(destination.Id, source with
                {
                    Kind = kind,
                    LocalFingerprint = group.Key,
                    RemoteRevision = kind == SyncOperationKind.MoveRemote ? source.RemoteRevision : destination.RemoteRevision,
                    DestinationPath = destination.Path,
                });
            }
        }
    }

    private static bool SameContents(LocalSyncEntry? local, SnapshotEntry? remote)
    {
        if (local is null || remote is null)
            return local is null && remote is null;
        return local.Directory || string.Equals(local.Fingerprint, remote.Digest, StringComparison.Ordinal);
    }

    private static bool HasAncestor(string path, HashSet<string> candidates)
    {
        for (var current = path; ;)
        {
            if (candidates.Contains(current))
                return true;
            var separator = current.LastIndexOf('/');
            if (separator < 0)
                return false;
            current = current[..separator];
        }
    }

    private static HashSet<string> Parents(IEnumerable<string> paths, StringComparer comparer)
    {
        var parents = new HashSet<string>(comparer);
        foreach (var path in paths)
        {
            for (var separator = path.LastIndexOf('/'); separator > 0; separator = path.LastIndexOf('/', separator - 1))
            {
                if (!parents.Add(path[..separator]))
                    break;
            }
        }
        return parents;
    }
}
