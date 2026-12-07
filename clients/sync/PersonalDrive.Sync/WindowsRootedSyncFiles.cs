using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Runtime.Versioning;
using System.Text;
using Microsoft.Win32.SafeHandles;

namespace PersonalDrive.Sync;

[SupportedOSPlatform("windows")]
public sealed class WindowsRootedSyncFiles : IRootedSyncFiles
{
    private const uint Read = 0x80000000;
    private const uint Write = 0x40000000;
    private const uint Delete = 0x00010000;
    private const uint ReadAttributes = 0x80;
    private const uint OpenExisting = 3;
    private const uint OpenAlways = 4;
    private const uint NoFollow = 0x02200000;

    public async Task VerifyAsync(JobIdentity job, string path, string? expectedFingerprint, CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        using var target = Scope.ForPath(job, path);
        if (expectedFingerprint is null)
        {
            try { _ = File.GetAttributes(target.Path); }
            catch (FileNotFoundException) { return; }
            throw new IOException("The local item is no longer absent.");
        }
        var directory = expectedFingerprint == "directory";
        using var current = OpenObject(target.Path, directory ? ReadAttributes : Read, OpenExisting, directory);
        if (current is null || (!directory && await FingerprintAsync(current, cancellationToken).ConfigureAwait(false) != expectedFingerprint))
            throw new IOException("The expected local item has changed.");
    }

    public Task<Stream> OpenReadAsync(JobIdentity job, string path, CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        using var target = Scope.ForPath(job, path);
        var handle = OpenObject(target.Path, Read, OpenExisting, directory: false)
            ?? throw new FileNotFoundException("The queued source no longer exists.", path);
        return Task.FromResult<Stream>(new FileStream(handle, FileAccess.Read));
    }

    public async Task MoveAsync(JobIdentity job, string source, string destination, string expectedFingerprint,
        CancellationToken cancellationToken)
    {
        if (string.Equals(source, destination, StringComparison.OrdinalIgnoreCase))
            throw new InvalidDataException("A local synchronization move must use distinct paths.");
        using var origin = Scope.ForPath(job, source);
        using var target = Scope.ForPath(job, destination);
        using var current = OpenObject(origin.Path, Read | Delete, OpenExisting, directory: false);
        if (current is null)
        {
            using var published = OpenObject(target.Path, Read, OpenExisting, directory: false);
            if (published is not null && await FingerprintAsync(published, cancellationToken).ConfigureAwait(false) == expectedFingerprint)
                return;
            throw new IOException("The local move source is unavailable.");
        }
        if (await FingerprintAsync(current, cancellationToken).ConfigureAwait(false) != expectedFingerprint)
            throw new IOException("The local move source changed.");
        cancellationToken.ThrowIfCancellationRequested();
        Rename(current, target.Path);
    }

    public async Task VerifyTreeAsync(JobIdentity job, string path, string manifest, CancellationToken cancellationToken)
    {
        using var target = Scope.ForPath(job, path);
        using var directory = WindowsDirectoryIdentityProvider.OpenDirectory(target.Path, allowDelete: false);
        await CheckTreeAsync(target.Path, manifest, cancellationToken).ConfigureAwait(false);
    }

    public async Task MoveTreeAsync(JobIdentity job, string source, string destination, string manifest,
        CancellationToken cancellationToken)
    {
        if (DirectoryMovePlanner.Below(source, destination, StringComparer.OrdinalIgnoreCase) ||
            DirectoryMovePlanner.Below(destination, source, StringComparer.OrdinalIgnoreCase))
            throw new InvalidDataException("A directory move requires disjoint paths.");
        using var origin = Scope.ForPath(job, source);
        using var target = Scope.ForPath(job, destination);
        using var directory = OpenObject(origin.Path, ReadAttributes | Delete, OpenExisting, directory: true);
        if (directory is null)
        {
            using var published = WindowsDirectoryIdentityProvider.OpenDirectory(target.Path, allowDelete: false);
            await CheckTreeAsync(target.Path, manifest, cancellationToken).ConfigureAwait(false);
            return;
        }
        await CheckTreeAsync(origin.Path, manifest, cancellationToken).ConfigureAwait(false);
        cancellationToken.ThrowIfCancellationRequested();
        Rename(directory, target.Path);
        try
        {
            await CheckTreeAsync(target.Path, manifest, CancellationToken.None).ConfigureAwait(false);
        }
        catch (IOException)
        {
            TryRestore(directory, origin.Path);
            throw;
        }
    }

    private static async Task CheckTreeAsync(string path, string manifest, CancellationToken token)
    {
        var scan = await new LocalSyncScanner().ScanAsync(path, _ => false, token).ConfigureAwait(false);
        var actual = DirectoryMovePlanner.Encode(scan.Entries.Select(item => new DirectoryMoveEntry(item.Path, item.Fingerprint))
            .Append(new("", "directory")));
        if (scan.Unavailable.Count != 0 || !string.Equals(actual, manifest, StringComparison.Ordinal))
            throw new IOException("The local directory tree has changed.");
    }

    public Task<Stream> OpenDownloadStagingAsync(JobIdentity job, Guid operation, CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        using var stage = Scope.ForStaging(job);
        var handle = OpenObject(stage.Part(operation), Read | Write, OpenAlways, directory: false)
            ?? throw new IOException("Cannot create the download staging file.");
        return Task.FromResult<Stream>(new FileStream(handle, FileAccess.ReadWrite));
    }

    public async Task PublishDownloadAsync(JobIdentity job, Guid operation, string path, string? expectedFingerprint,
        string downloadedFingerprint, CancellationToken cancellationToken)
    {
        using var target = Scope.ForPath(job, path);
        using var stage = Scope.ForStaging(job);
        var backup = stage.Backup(operation);
        using var current = OpenObject(target.Path, Read | Delete, OpenExisting, directory: false);
        if (current is not null)
        {
            var actual = await FingerprintAsync(current, cancellationToken).ConfigureAwait(false);
            if (actual == downloadedFingerprint)
                return;
            if (expectedFingerprint is null || actual != expectedFingerprint)
                throw new IOException("The local download target has changed.");
        }
        else if (expectedFingerprint is not null)
        {
            using var previous = OpenObject(backup, Read, OpenExisting, directory: false);
            if (previous is null || await FingerprintAsync(previous, cancellationToken).ConfigureAwait(false) != expectedFingerprint)
                throw new IOException("The previous download target cannot be established.");
        }

        using var incoming = OpenObject(stage.Part(operation), Read | Delete, OpenExisting, directory: false)
            ?? throw new IOException("The verified download is missing.");
        if (await FingerprintAsync(incoming, cancellationToken).ConfigureAwait(false) != downloadedFingerprint)
            throw new InvalidDataException("The staged download changed before publication.");
        cancellationToken.ThrowIfCancellationRequested();
        if (current is not null)
            Rename(current, backup);
        try
        {
            Rename(incoming, target.Path);
        }
        catch (IOException) when (current is not null)
        {
            // A concurrent destination is preserved. The prior version stays in staging if rollback cannot reclaim the name.
            TryRestore(current, target.Path);
            throw;
        }
    }

    public Task CreateDirectoryAsync(JobIdentity job, Guid operation, string path, CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        using var target = Scope.ForPath(job, path);
        Directory.CreateDirectory(target.Path);
        using var verified = WindowsDirectoryIdentityProvider.OpenDirectory(target.Path, allowDelete: false);
        return Task.CompletedTask;
    }

    public async Task PreserveConflictAsync(JobIdentity job, Guid operation, string path, string expectedFingerprint,
        CancellationToken cancellationToken)
    {
        var slash = path.LastIndexOf('/');
        var sibling = path[..(slash + 1)] + "Conflict " + operation.ToString("N");
        using var target = Scope.ForPath(job, sibling);
        using var stage = Scope.ForStaging(job);
        using var existing = OpenObject(target.Path, Read, OpenExisting, directory: false);
        if (existing is not null)
        {
            if (await FingerprintAsync(existing, cancellationToken).ConfigureAwait(false) == expectedFingerprint)
                return;
            throw new IOException("The conflict copy destination is occupied.");
        }
        using var previous = OpenObject(stage.Backup(operation), Read | Delete, OpenExisting, directory: false);
        if (previous is null || await FingerprintAsync(previous, cancellationToken).ConfigureAwait(false) != expectedFingerprint)
            throw new IOException("The prior local conflict version is unavailable.");
        cancellationToken.ThrowIfCancellationRequested();
        Rename(previous, target.Path);
    }

    public async Task DeleteAsync(JobIdentity job, Guid operation, string path, string expectedFingerprint, bool directory,
        CancellationToken cancellationToken)
    {
        using var target = Scope.ForPath(job, path);
        using var stage = Scope.ForStaging(job);
        using var current = OpenObject(target.Path, (directory ? ReadAttributes : Read) | Delete, OpenExisting, directory);
        var backup = stage.Backup(operation);
        if (current is null)
        {
            if (directory && Directory.Exists(backup) && Directory.EnumerateFileSystemEntries(backup).Any())
                throw new IOException("The staged directory contains unobserved content.");
            return;
        }
        if (directory ? expectedFingerprint != "directory" || Directory.EnumerateFileSystemEntries(target.Path).Any()
            : await FingerprintAsync(current, cancellationToken).ConfigureAwait(false) != expectedFingerprint)
            throw new IOException("The local deletion target has changed.");
        cancellationToken.ThrowIfCancellationRequested();
        Rename(current, backup);
        if (directory && Directory.EnumerateFileSystemEntries(backup).Any())
        {
            TryRestore(current, target.Path);
            throw new IOException("The directory gained content during deletion.");
        }
    }

    public async Task DeleteTreeAsync(JobIdentity job, Guid operation, string path, string manifest,
        CancellationToken cancellationToken)
    {
        using var target = Scope.ForPath(job, path);
        using var stage = Scope.ForStaging(job);
        var backup = stage.Backup(operation);
        using var current = OpenObject(target.Path, ReadAttributes | Delete, OpenExisting, directory: true);
        if (current is null)
        {
            using var previous = WindowsDirectoryIdentityProvider.OpenDirectory(backup, allowDelete: false);
            await CheckTreeAsync(backup, manifest, cancellationToken).ConfigureAwait(false);
            return;
        }
        await CheckTreeAsync(target.Path, manifest, cancellationToken).ConfigureAwait(false);
        cancellationToken.ThrowIfCancellationRequested();
        Rename(current, backup);
        try
        {
            await CheckTreeAsync(backup, manifest, CancellationToken.None).ConfigureAwait(false);
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
            TryRestore(current, target.Path);
            throw;
        }
    }

    private static SafeFileHandle? OpenObject(string path, uint access, uint mode, bool directory)
    {
        var handle = WindowsDirectoryIdentityProvider.CreateFile(path, access, 1, IntPtr.Zero, mode, NoFollow, IntPtr.Zero);
        if (handle.IsInvalid)
        {
            var error = Marshal.GetLastPInvokeError();
            handle.Dispose();
            if (error == 2 && mode == OpenExisting)
                return null;
            throw new IOException("Cannot open the local synchronization item.", new Win32Exception(error));
        }
        try
        {
            var attributes = WindowsDirectoryIdentityProvider.ReadAttributes(handle);
            if (attributes.HasFlag(FileAttributes.ReparsePoint) || attributes.HasFlag(FileAttributes.Directory) != directory)
                throw new IOException("Unexpected type or reparse point at the local synchronization item.");
            return handle;
        }
        catch
        {
            handle.Dispose();
            throw;
        }
    }

    private static async Task<string> FingerprintAsync(SafeFileHandle handle, CancellationToken token)
    {
        using var hasher = Blake3.Hasher.New();
        var buffer = new byte[128 * 1024];
        long offset = 0;
        int read;
        while ((read = await RandomAccess.ReadAsync(handle, buffer, offset, token).ConfigureAwait(false)) != 0)
        {
            hasher.Update(buffer.AsSpan(0, read));
            offset += read;
        }
        return hasher.Finalize().ToString().ToLowerInvariant();
    }

    private static void TryRestore(SafeFileHandle handle, string path)
    {
        try { Rename(handle, path); }
        catch (IOException) { }
    }

    private static void Rename(SafeFileHandle handle, string destination)
    {
        var name = Encoding.Unicode.GetBytes(destination + "\0");
        var nameOffset = IntPtr.Size * 2 + sizeof(uint);
        var structure = new byte[nameOffset + name.Length];
        BitConverter.GetBytes(name.Length - sizeof(char)).CopyTo(structure, IntPtr.Size * 2);
        name.CopyTo(structure, nameOffset);
        if (!SetFileInformationByHandle(handle, 3, structure, (uint)structure.Length))
            throw new IOException("Cannot publish the local synchronization change.", new Win32Exception(Marshal.GetLastPInvokeError()));
    }

    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool SetFileInformationByHandle(SafeFileHandle handle, int informationClass, byte[] information, uint length);

    private sealed class Scope : IDisposable
    {
        private readonly List<SafeFileHandle> pinned = [];
        public string Path { get; private set; } = "";

        public static Scope ForPath(JobIdentity job, string relative)
        {
            var parts = relative.Split('/');
            foreach (var part in parts)
                ValidateName(part);
            var full = System.IO.Path.Combine(System.IO.Path.GetFullPath(job.LocalRoot), System.IO.Path.Combine(parts));
            return Pin(job, full, System.IO.Path.GetDirectoryName(full)!);
        }

        public static Scope ForStaging(JobIdentity job)
        {
            var root = System.IO.Path.GetFullPath(job.LocalRoot);
            using var parent = Pin(job, root, root);
            var stage = System.IO.Path.Combine(root, LocalSyncScanner.StagingDirectory);
            Directory.CreateDirectory(stage);
            return Pin(job, stage, stage);
        }

        public string Part(Guid operation) => System.IO.Path.Combine(Path, operation.ToString("N") + ".part");
        public string Backup(Guid operation) => System.IO.Path.Combine(Path, operation.ToString("N") + ".previous");

        private static Scope Pin(JobIdentity job, string full, string parent)
        {
            var scope = new Scope { Path = full };
            try
            {
                var parents = new Stack<string>();
                for (var directory = new DirectoryInfo(parent); directory is not null; directory = directory.Parent)
                    parents.Push(directory.FullName);
                foreach (var path in parents)
                    scope.pinned.Add(WindowsDirectoryIdentityProvider.OpenDirectory(path, allowDelete: false));
                if (job.ExpectedLocalIdentity is { } expected &&
                    new WindowsDirectoryIdentityProvider().ReadAncestry(job.LocalRoot)[0] != expected)
                    throw new IOException("The local synchronization root identity changed before publication.");
                return scope;
            }
            catch
            {
                scope.Dispose();
                throw;
            }
        }

        private static void ValidateName(string name)
        {
            var stem = name.Split('.')[0].TrimEnd(' ').ToUpperInvariant();
            if (name.Length == 0 || name is "." or ".." || name.EndsWith('.') || name.EndsWith(' ') ||
                name.IndexOfAny(System.IO.Path.GetInvalidFileNameChars()) >= 0 ||
                LocalSyncScanner.IsReserved(name) ||
                stem is "CON" or "PRN" or "AUX" or "NUL" or "CONIN$" or "CONOUT$" ||
                (stem.Length == 4 && (stem.StartsWith("COM", StringComparison.Ordinal) || stem.StartsWith("LPT", StringComparison.Ordinal)) &&
                    "0123456789¹²³".Contains(stem[3])))
                throw new InvalidDataException("The name is unavailable on Windows.");
        }

        public void Dispose()
        {
            foreach (var handle in pinned)
                handle.Dispose();
        }
    }
}
