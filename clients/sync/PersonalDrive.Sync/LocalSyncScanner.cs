namespace PersonalDrive.Sync;

public sealed record LocalScan(IReadOnlyList<LocalSyncEntry> Entries, IReadOnlyList<string> Unavailable);

public interface ILocalSyncScanner
{
    Task<LocalScan> ScanAsync(string root, Func<string, bool> excluded, CancellationToken cancellationToken);
}

public sealed class LocalSyncScanner : ILocalSyncScanner
{
    internal const string StagingDirectory = ".personal-drive-sync-stage";

    internal static bool IsReserved(string path) => path.Split('/')
        .Any(part => part.Equals(StagingDirectory, StringComparison.OrdinalIgnoreCase));

    public async Task<LocalScan> ScanAsync(string root, Func<string, bool> excluded, CancellationToken cancellationToken)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(root);
        ArgumentNullException.ThrowIfNull(excluded);
        var directory = new DirectoryInfo(Path.GetFullPath(root));
        for (var current = directory; current is not null; current = current.Parent)
        {
            if (!current.Exists || current.Attributes.HasFlag(FileAttributes.ReparsePoint))
                throw new IOException("The synchronization root is unavailable or uses a reparse point.");
        }

        var entries = new List<LocalSyncEntry>();
        var unavailable = new List<string>();
        var pending = new Stack<(DirectoryInfo Directory, string Prefix)>();
        pending.Push((directory, ""));
        var buffer = new byte[128 * 1024];
        while (pending.TryPop(out var folder))
        {
            cancellationToken.ThrowIfCancellationRequested();
            FileSystemInfo[] children;
            try
            {
                folder.Directory.Refresh();
                if (!folder.Directory.Exists || folder.Directory.Attributes.HasFlag(FileAttributes.ReparsePoint))
                    throw new IOException("The directory changed during scanning.");
                children = folder.Directory.GetFileSystemInfos();
            }
            catch (Exception error) when (folder.Prefix.Length != 0 && error is IOException or UnauthorizedAccessException)
            {
                unavailable.Add(folder.Prefix);
                continue;
            }
            foreach (var child in children)
            {
                cancellationToken.ThrowIfCancellationRequested();
                var path = folder.Prefix.Length == 0 ? child.Name : folder.Prefix + "/" + child.Name;
                if (IsReserved(path))
                    continue;
                if (excluded(path))
                {
                    unavailable.Add(path);
                    continue;
                }
                try
                {
                    var attributes = child.Attributes;
                    if (attributes.HasFlag(FileAttributes.ReparsePoint))
                    {
                        unavailable.Add(path);
                        continue;
                    }
                    if (child is DirectoryInfo subdirectory)
                    {
                        entries.Add(new(path, true, "directory"));
                        pending.Push((subdirectory, path));
                    }
                    else
                    {
                        entries.Add(new(path, false, await FingerprintAsync((FileInfo)child, buffer, cancellationToken)
                            .ConfigureAwait(false)));
                    }
                }
                catch (Exception error) when (error is IOException or UnauthorizedAccessException)
                {
                    unavailable.Add(path);
                }
            }
        }
        return new(entries, unavailable);
    }

    private static async Task<string> FingerprintAsync(FileInfo file, byte[] buffer, CancellationToken cancellationToken)
    {
        var before = (file.Length, file.LastWriteTimeUtc);
        using var hasher = Blake3.Hasher.New();
        await using var stream = new FileStream(file.FullName, FileMode.Open, FileAccess.Read, FileShare.Read,
            bufferSize: 1, FileOptions.Asynchronous | FileOptions.SequentialScan);
        if (file.Attributes.HasFlag(FileAttributes.ReparsePoint) || stream.Length != before.Length)
            throw new IOException("The file changed during scanning.");
        long length = 0;
        int read;
        while ((read = await stream.ReadAsync(buffer, cancellationToken).ConfigureAwait(false)) != 0)
        {
            hasher.Update(buffer.AsSpan(0, read));
            length += read;
        }
        file.Refresh();
        if (!file.Exists || file.Attributes.HasFlag(FileAttributes.ReparsePoint) || length != before.Length ||
            (file.Length, file.LastWriteTimeUtc) != before)
            throw new IOException("The file changed during scanning.");
        return hasher.Finalize().ToString().ToLowerInvariant();
    }
}
