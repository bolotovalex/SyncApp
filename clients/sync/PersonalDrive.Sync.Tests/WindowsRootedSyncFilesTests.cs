using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class WindowsRootedSyncFilesTests
{
    [TestMethod]
    public async Task DirectoryMovePreservesWholeTreeAndRefusesUnexpectedChildren()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("Windows publication is platform-specific.");
            return;
        }
        var root = Directory.CreateTempSubdirectory("personal-drive-tree-move-");
        try
        {
            var source = root.CreateSubdirectory("old");
            source.CreateSubdirectory("empty");
            await File.WriteAllTextAsync(Path.Combine(source.FullName, "file"), "abc");
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            var manifest = $$"""
                [{"Path":"","Fingerprint":"directory"},{"Path":"empty","Fingerprint":"directory"},{"Path":"file","Fingerprint":"{{digest}}"}]
                """;
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", root.FullName);
            var files = new WindowsRootedSyncFiles();
            await File.WriteAllTextAsync(Path.Combine(source.FullName, "extra"), "unobserved");
            await Assert.ThrowsExactlyAsync<IOException>(async () =>
            {
                if (OperatingSystem.IsWindows())
                    await files.MoveTreeAsync(job, "old", "new", manifest, default);
            });
            File.Move(Path.Combine(source.FullName, "extra"), Path.Combine(root.FullName, "extra"));
            await files.MoveTreeAsync(job, "old", "new", manifest, default);
            await files.MoveTreeAsync(job, "old", "new", manifest, default);
            Assert.IsFalse(Directory.Exists(source.FullName));
            Assert.IsTrue(Directory.Exists(Path.Combine(root.FullName, "new", "empty")));
            Assert.AreEqual("abc", await File.ReadAllTextAsync(Path.Combine(root.FullName, "new", "file")));
            var removal = Guid.NewGuid();
            await files.DeleteTreeAsync(job, removal, "new", manifest, default);
            await files.DeleteTreeAsync(job, removal, "new", manifest, default);
            Assert.IsFalse(Directory.Exists(Path.Combine(root.FullName, "new")));
            var retired = Path.Combine(root.FullName, ".personal-drive-sync-stage", removal.ToString("N") + ".previous");
            Assert.IsTrue(Directory.Exists(Path.Combine(retired, "empty")));
            Assert.AreEqual("abc", await File.ReadAllTextAsync(Path.Combine(retired, "file")));
        }
        finally { root.Delete(recursive: true); }
    }
    [TestMethod]
    public async Task IncomingMoveRejectsOccupiedDestinationAndSurvivesRetry()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("Windows publication is platform-specific.");
            return;
        }
        var root = Directory.CreateTempSubdirectory("personal-drive-incoming-move-");
        try
        {
            var files = new WindowsRootedSyncFiles();
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", root.FullName);
            var source = Path.Combine(root.FullName, "old");
            var target = Path.Combine(root.FullName, "new");
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            await File.WriteAllTextAsync(source, "abc");
            await File.WriteAllTextAsync(target, "local edit");
            await Assert.ThrowsExactlyAsync<IOException>(async () =>
            {
                if (OperatingSystem.IsWindows())
                    await files.MoveAsync(job, "old", "new", digest, default);
            });
            Assert.AreEqual("abc", await File.ReadAllTextAsync(source));
            Assert.AreEqual("local edit", await File.ReadAllTextAsync(target));
            File.Move(target, target + ".saved");
            await files.MoveAsync(job, "old", "new", digest, default);
            await files.MoveAsync(job, "old", "new", digest, default);
            Assert.IsFalse(File.Exists(source));
            Assert.AreEqual("abc", await File.ReadAllTextAsync(target));
        }
        finally { root.Delete(recursive: true); }
    }

    [TestMethod]
    public async Task PublishesVerifiedBytesAndPreservesConcurrentEdits()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("Windows publication is platform-specific.");
            return;
        }
        var root = Directory.CreateTempSubdirectory("personal-drive-publish-");
        try
        {
            var files = new WindowsRootedSyncFiles();
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", root.FullName);
            var operation = Guid.NewGuid();
            var target = Path.Combine(root.FullName, "file");
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            await using (var stage = await files.OpenDownloadStagingAsync(job, operation, default))
                await stage.WriteAsync("abc"u8.ToArray());
            await files.PublishDownloadAsync(job, operation, "file", null, digest, default);
            await files.PublishDownloadAsync(job, operation, "file", null, digest, default);
            Assert.AreEqual("abc", await File.ReadAllTextAsync(target));
            await Assert.ThrowsExactlyAsync<IOException>(async () =>
            {
                if (OperatingSystem.IsWindows())
                    await files.DeleteAsync(job, Guid.NewGuid(), "file", "stale", false, default);
            });
            Assert.AreEqual("abc", await File.ReadAllTextAsync(target));
            var replacement = Guid.NewGuid();
            var nextDigest = Blake3.Hasher.Hash("new"u8).ToString().ToLowerInvariant();
            await using (var stage = await files.OpenDownloadStagingAsync(job, replacement, default))
                await stage.WriteAsync("new"u8.ToArray());
            await files.PublishDownloadAsync(job, replacement, "file", digest, nextDigest, default);
            Assert.AreEqual("new", await File.ReadAllTextAsync(target));
            var previous = Path.Combine(root.FullName, ".personal-drive-sync-stage", replacement.ToString("N") + ".previous");
            Assert.AreEqual("abc", await File.ReadAllTextAsync(previous));
            var conflict = Path.Combine(root.FullName, "Conflict " + replacement.ToString("N"));
            await File.WriteAllTextAsync(conflict, "another edit");
            await Assert.ThrowsExactlyAsync<IOException>(async () =>
            {
                if (OperatingSystem.IsWindows())
                    await files.PreserveConflictAsync(job, replacement, "file", digest, default);
            });
            Assert.AreEqual("another edit", await File.ReadAllTextAsync(conflict));
            Assert.AreEqual("abc", await File.ReadAllTextAsync(previous));
            File.Move(conflict, conflict + ".occupied");
            await files.PreserveConflictAsync(job, replacement, "file", digest, default);
            await files.PreserveConflictAsync(job, replacement, "file", digest, default);
            Assert.AreEqual("abc", await File.ReadAllTextAsync(conflict));
            await files.DeleteAsync(job, Guid.NewGuid(), "file", nextDigest, false, default);
            Assert.IsFalse(File.Exists(target));
            await files.CreateDirectoryAsync(job, Guid.NewGuid(), "empty", default);
            await files.DeleteAsync(job, Guid.NewGuid(), "empty", "directory", true, default);
            Assert.IsFalse(Directory.Exists(Path.Combine(root.FullName, "empty")));
        }
        finally { root.Delete(recursive: true); }
    }
}
