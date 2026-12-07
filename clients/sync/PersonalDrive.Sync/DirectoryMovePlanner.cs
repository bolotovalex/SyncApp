using System.Text.Json;

namespace PersonalDrive.Sync;

internal sealed record DirectoryMoveEntry(string Path, string Fingerprint);

internal static class DirectoryMovePlanner
{
    public static IReadOnlyList<QueuedOperation> Find(SyncDirection direction, IReadOnlyList<LocalSyncEntry> local,
        IReadOnlyList<SnapshotEntry> remote, IReadOnlyList<FileBaseline> baselines, IEnumerable<string> blocked,
        StringComparer comparer)
    {
        var result = new List<QueuedOperation>();
        var unavailable = blocked.ToArray();
        var localPaths = local.Select(item => item.Path).ToHashSet(comparer);
        var remotePaths = remote.Select(item => item.Path).ToHashSet(comparer);
        var reference = baselines.Where(item => item.LocalFingerprint is not null && item.RemoteRevision is not null)
            .ToLookup(item => item.Path, comparer);
        var left = local.Select(item => new Observation(item.Path, item.Directory, item.Fingerprint, null, false)).ToArray();
        var right = remote.Select(item => new Observation(item.Path, item.Directory, item.Directory ? "directory" : item.Digest,
            item.Revision, item.RevisionStale)).ToArray();
        if (direction is SyncDirection.TwoWay or SyncDirection.UploadOnly)
            FindDirection(right, left, localPaths, remotePaths, outbound: true);
        if (direction is SyncDirection.TwoWay or SyncDirection.DownloadOnly)
            FindDirection(left, right, remotePaths, localPaths, outbound: false);
        return result;

        void FindDirection(Observation[] before, Observation[] after, HashSet<string> afterPaths,
            HashSet<string> beforePaths, bool outbound)
        {
            var removed = Candidates(before, afterPaths).Where(item => reference[item.Path].Count() == 1)
                .Select(item => (Root: item, Tree: Manifest(before, item.Path, verifyBaseline: true, outbound)))
                .Where(item => item.Tree is not null).ToLookup(item => item.Tree!, StringComparer.Ordinal);
            var added = Candidates(after, beforePaths)
                .Where(item => !baselines.Any(baseline => Below(baseline.Path, item.Path, comparer) &&
                    (baseline.LocalFingerprint is not null || baseline.RemoteRevision is not null)))
                .Select(item => (Root: item, Tree: Manifest(after, item.Path, verifyBaseline: false, outbound)))
                .Where(item => item.Tree is not null).ToLookup(item => item.Tree!, StringComparer.Ordinal);
            foreach (var group in added)
            {
                if (group.Count() != 1 || removed[group.Key].Count() != 1)
                    continue;
                var source = removed[group.Key].Single().Root;
                var target = group.Single().Root;
                if (Overlaps(source.Path, target.Path) || unavailable.Any(path => Overlaps(path, source.Path) || Overlaps(path, target.Path)) ||
                    result.Any(move => Overlaps(move.Path, source.Path) || Overlaps(move.Path, target.Path) ||
                        Overlaps(move.DestinationPath!, source.Path) || Overlaps(move.DestinationPath!, target.Path)))
                    continue;
                if ((outbound ? source.Revision : target.Revision) is not { } revision)
                    continue;
                result.Add(new(Guid.NewGuid(), outbound ? SyncOperationKind.MoveRemoteDirectory : SyncOperationKind.MoveLocalDirectory,
                    source.Path, revision, "directory", target.Path, group.Key));
            }
        }

        IEnumerable<Observation> Candidates(Observation[] entries, HashSet<string> other) =>
            entries.Where(item => item.Directory && !other.Contains(item.Path) &&
                (!item.Path.Contains('/') || other.Contains(item.Path[..item.Path.LastIndexOf('/')])));

        string? Manifest(Observation[] entries, string root, bool verifyBaseline, bool outbound)
        {
            var tree = entries.Where(item => Below(item.Path, root, comparer)).OrderBy(item => item.Path, StringComparer.Ordinal).ToArray();
            if (tree.Any(item => item.Fingerprint is null) || tree.Select(item => item.Path).Distinct(comparer).Count() != tree.Length)
                return null;
            if (verifyBaseline)
            {
                if (tree.Any(item => reference[item.Path].Count() != 1 ||
                    reference[item.Path].Single().Path != item.Path ||
                    (outbound ? item.Stale || (!item.Directory && reference[item.Path].Single().RemoteRevision != item.Revision)
                        : reference[item.Path].Single().LocalFingerprint != item.Fingerprint)) ||
                    baselines.Any(item => Below(item.Path, root, comparer) && item.LocalFingerprint is not null &&
                        item.RemoteRevision is not null && !tree.Any(entry => entry.Path == item.Path)))
                    return null;
            }
            return Encode(tree.Select(item => new DirectoryMoveEntry(item.Path.Length == root.Length ? "" : item.Path[(root.Length + 1)..],
                item.Fingerprint!)));
        }

        bool Overlaps(string a, string b) => Below(a, b, comparer) || Below(b, a, comparer);
    }

    internal static bool Below(string path, string root, StringComparer comparer) =>
        comparer.Equals(path, root) || (path.Length > root.Length && path[root.Length] == '/' &&
            comparer.Equals(path[..root.Length], root));

    internal static string Encode(IEnumerable<DirectoryMoveEntry> entries) =>
        JsonSerializer.Serialize(entries.OrderBy(item => item.Path, StringComparer.Ordinal));

    private sealed record Observation(string Path, bool Directory, string? Fingerprint, string? Revision, bool Stale);
}
