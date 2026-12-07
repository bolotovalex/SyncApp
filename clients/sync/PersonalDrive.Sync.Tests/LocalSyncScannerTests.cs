using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class LocalSyncScannerTests
{
    [TestMethod]
    public async Task ScanHashesHiddenFilesAndProtectsExcludedSubtrees()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-scan-");
        try
        {
            await File.WriteAllTextAsync(Path.Combine(root.FullName, ".hidden"), "abc");
            var ignored = root.CreateSubdirectory("ignored");
            await File.WriteAllTextAsync(Path.Combine(ignored.FullName, "data"), "secret");
            var scan = await new LocalSyncScanner().ScanAsync(root.FullName, path => path == "ignored", default);
            Assert.AreEqual(".hidden", scan.Entries.Single().Path);
            Assert.AreEqual("6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85",
                scan.Entries.Single().Fingerprint);
            CollectionAssert.AreEqual(new[] { "ignored" }, scan.Unavailable.ToArray());
            var plan = SyncPlanner.Plan(SyncDirection.TwoWay, scan.Entries,
                [new("ignored", "folder", true, null, null), new("ignored/data", "revision", false, "hash", 6)],
                [new("ignored/data", "hash", "revision")], [], false, scan.Unavailable);
            Assert.AreEqual(".hidden", plan.Operations.Single().Path);
        }
        finally { root.Delete(recursive: true); }
    }
}
