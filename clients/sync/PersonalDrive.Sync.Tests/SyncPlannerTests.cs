using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncPlannerTests
{
    [TestMethod]
    [DataRow(SyncDirection.TwoWay, true, true)]
    [DataRow(SyncDirection.UploadOnly, true, false)]
    [DataRow(SyncDirection.DownloadOnly, false, true)]
    [DataRow(SyncDirection.Backup, false, false)]
    public void DeletionsFollowDirection(SyncDirection direction, bool deleteRemote, bool deleteLocal)
    {
        var plan = SyncPlanner.Plan(direction, [new("deleted-remotely", false, "baseline")],
            [File("deleted-locally", "r1", "baseline"), File("remote-only", "r1", "new")],
            [new("deleted-remotely", "baseline", "r1"), new("deleted-locally", "baseline", "r1")], [], true);
        Assert.AreEqual(deleteRemote, plan.Operations.Any(operation => operation.Kind == SyncOperationKind.DeleteRemote));
        Assert.AreEqual(deleteLocal, plan.Operations.Any(operation => operation.Kind == SyncOperationKind.DeleteLocal));
        Assert.AreEqual(deleteLocal, plan.Operations.Any(operation => operation.Kind == SyncOperationKind.Download));
        Assert.HasCount(0, plan.Conflicts);
    }

    [TestMethod]
    public void ConflictsBlockDescendantsWhileUnrelatedWorkContinues()
    {
        var plan = SyncPlanner.Plan(SyncDirection.TwoWay,
            [new("a", true, "directory"), new("conflict", false, "local"), new("pending", false, "changed"), new("upload", false, "local")],
            [new("A", "dir-rev", true, null, null), File("A/child", "r1", "remote"),
                File("conflict", "r2", "remote"), File("unchanged", "r1", "same")],
            [new("conflict", "before", "r1")],
            [new(Guid.NewGuid(), SyncOperationKind.Upload, "pending", null, "previous")], false);
        CollectionAssert.AreEquivalent(new[] { SyncConflictKind.PathCollision },
            plan.Conflicts.Select(conflict => conflict.Kind).ToArray());
        CollectionAssert.AreEquivalent(new[] { "conflict", "unchanged", "upload" }, plan.Operations.Select(operation => operation.Path).ToArray());
        Assert.AreEqual(SyncOperationKind.KeepBothDownload, plan.Operations.Single(operation => operation.Path == "conflict").Kind);
    }

    [TestMethod]
    public void EqualFilesConvergeAndDeletesDoNotRemoveUnseenRemoteChildren()
    {
        var plan = SyncPlanner.Plan(SyncDirection.UploadOnly, [new("equal", false, "same")],
            [File("equal", "r2", "same"), new("folder", "r1", true, null, null), File("folder/new", "r2", "new")],
            [new("folder", "directory", "r1")], [], true);
        Assert.AreEqual(new FileBaseline("equal", "same", "r2"), plan.Converged.Single());
        Assert.AreEqual(SyncConflictKind.NonEmptyDirectory, plan.Conflicts.Single().Kind);
        Assert.HasCount(0, plan.Operations);
    }

    private static SnapshotEntry File(string path, string revision, string digest) => new(path, revision, false, digest, 1);

    [TestMethod]
    public void LocalRenamePairsOnlyUniqueAndUnchangedContents()
    {
        LocalSyncEntry[] local = [new("new", false, "same")];
        SnapshotEntry[] remote = [File("old", "r1", "same")];
        FileBaseline[] prior = [new("old", "same", "r1")];
        var move = SyncPlanner.Plan(SyncDirection.TwoWay, local, remote, prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.MoveRemote, move.Kind);
        Assert.AreEqual("old", move.Path);
        Assert.AreEqual("new", move.DestinationPath);
        Assert.AreEqual("r1", move.RemoteRevision);
        Assert.HasCount(0, SyncPlanner.Plan(SyncDirection.TwoWay, local, remote, prior, [move], false).Operations);

        var backup = SyncPlanner.Plan(SyncDirection.Backup, local, remote, prior, [], false);
        Assert.AreEqual(SyncOperationKind.Upload, backup.Operations.Single().Kind);
        var edited = SyncPlanner.Plan(SyncDirection.TwoWay, local, [File("old", "r2", "edit")], prior, [], false);
        Assert.AreEqual(SyncConflictKind.ConcurrentChange, edited.Conflicts.Single().Kind);
        Assert.IsFalse(edited.Operations.Any(operation => operation.Kind == SyncOperationKind.MoveRemote));
    }

    [TestMethod]
    public void RemoteRenameReusesOnlyUnchangedLocalBytes()
    {
        LocalSyncEntry[] local = [new("old", false, "same")];
        SnapshotEntry[] remote = [File("new", "r2", "same")];
        FileBaseline[] prior = [new("old", "same", "r1")];
        var move = SyncPlanner.Plan(SyncDirection.DownloadOnly, local, remote, prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.MoveLocal, move.Kind);
        Assert.AreEqual("old", move.Path);
        Assert.AreEqual("new", move.DestinationPath);
        Assert.AreEqual("r2", move.RemoteRevision);
        var edited = SyncPlanner.Plan(SyncDirection.TwoWay, [new("old", false, "different")], remote, prior, [], false);
        Assert.AreEqual(SyncConflictKind.ConcurrentChange, edited.Conflicts.Single().Kind);
        Assert.AreEqual(SyncOperationKind.Download, edited.Operations.Single().Kind);
    }
}
