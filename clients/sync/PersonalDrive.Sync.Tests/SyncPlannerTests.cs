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

    [TestMethod]
    public void DirectoryMovesRequireFullTreeAndRespectDirectionAndExclusions()
    {
        LocalSyncEntry[] local = [new("new", true, "directory"), new("new/empty", true, "directory"), new("new/file", false, "same")];
        SnapshotEntry[] remote = [new("old", "root-r", true, null, null), new("old/empty", "empty-r", true, null, null),
            File("old/file", "file-r", "same")];
        FileBaseline[] prior = [new("old", "directory", "root-r"), new("old/empty", "directory", "empty-r"),
            new("old/file", "same", "file-r")];
        var move = SyncPlanner.Plan(SyncDirection.TwoWay, local, remote, prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.MoveRemoteDirectory, move.Kind);
        Assert.AreEqual("old", move.Path);
        Assert.AreEqual("new", move.DestinationPath);
        StringAssert.Contains(move.TreeManifest!, "\"empty\"");
        Assert.IsFalse(SyncPlanner.Plan(SyncDirection.Backup, local, remote, prior, [], false).Operations
            .Any(item => item.Kind == SyncOperationKind.MoveRemoteDirectory));
        Assert.IsFalse(SyncPlanner.Plan(SyncDirection.TwoWay, local, remote, prior, [], false, ["old/file"]).Operations
            .Any(item => item.Kind == SyncOperationKind.MoveRemoteDirectory));
        Assert.IsFalse(SyncPlanner.Plan(SyncDirection.TwoWay, local[..2], remote, prior, [], false).Operations
            .Any(item => item.Kind == SyncOperationKind.MoveRemoteDirectory));
        var inbound = SyncPlanner.Plan(SyncDirection.DownloadOnly,
            local.Select(item => item with { Path = "old" + item.Path[3..] }).ToArray(),
            remote.Select(item => item with { Path = "new" + item.Path[3..] }).ToArray(), prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.MoveLocalDirectory, inbound.Kind);
    }

    [TestMethod]
    public void DirectoryDeletionRequiresEveryDescendantToMatchTheBaseline()
    {
        LocalSyncEntry[] local = [new("tree", true, "directory"), new("tree/file", false, "same")];
        SnapshotEntry[] remote = [new("tree", "root-r", true, null, null), File("tree/file", "file-r", "same")];
        FileBaseline[] prior = [new("tree", "directory", "root-r"), new("tree/file", "same", "file-r")];
        var outgoing = SyncPlanner.Plan(SyncDirection.TwoWay, [], remote, prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.DeleteRemoteDirectory, outgoing.Kind);
        Assert.AreEqual("root-r", outgoing.RemoteRevision);
        StringAssert.Contains(outgoing.TreeManifest!, "\"file\"");
        var incoming = SyncPlanner.Plan(SyncDirection.DownloadOnly, local, [], prior, [], false).Operations.Single();
        Assert.AreEqual(SyncOperationKind.DeleteLocalDirectory, incoming.Kind);
        Assert.AreEqual(outgoing.TreeManifest, incoming.TreeManifest);
        var concurrent = SyncPlanner.Plan(SyncDirection.UploadOnly, [], [remote[0], File("tree/file", "new", "edit")], prior, [], false);
        Assert.HasCount(0, concurrent.Operations);
        Assert.AreEqual(SyncConflictKind.NonEmptyDirectory, concurrent.Conflicts.Single().Kind);
        var excluded = SyncPlanner.Plan(SyncDirection.TwoWay, [], remote, prior, [], false, excluded: path => path == "tree/file");
        Assert.HasCount(0, excluded.Operations);
        Assert.HasCount(0, SyncPlanner.Plan(SyncDirection.Backup, [], remote, prior, [], false).Operations);
    }
}
