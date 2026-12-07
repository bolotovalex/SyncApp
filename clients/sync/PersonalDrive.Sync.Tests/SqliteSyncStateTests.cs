using Microsoft.VisualStudio.TestTools.UnitTesting;

[assembly: Parallelize(Scope = ExecutionScope.MethodLevel)]

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SqliteSyncStateTests
{
    [TestMethod]
    public void RestartPreservesCursorOperationIdentityAndBaseline()
    {
        using var fixture = new Fixture();
        var state = fixture.Open();
        var job = fixture.Job;
        var operation = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Upload, "file.txt", "rev-1", "hash-2");
        Assert.IsTrue(state.TryQueueBatch(job.Id, state.ReadCheckpoint(job.Id), "checkpoint-1", [operation]));

        state = fixture.Open();
        Assert.AreEqual(new JobCheckpoint(1, "checkpoint-1"), state.ReadCheckpoint(job.Id));
        CollectionAssert.AreEqual(new[] { operation }, state.ReadQueue(job.Id).ToArray());
        Assert.AreEqual(operation.Id.ToString("N"), state.ReadQueue(job.Id).Single().IdempotencyKey);
        var baseline = new FileBaseline(operation.Path, "hash-2", "rev-2");
        Assert.IsTrue(state.TryComplete(job.Id, operation.Id, baseline));

        state = fixture.Open();
        Assert.IsFalse(state.TryComplete(job.Id, operation.Id, baseline));
        Assert.HasCount(0, state.ReadQueue(job.Id));
        CollectionAssert.AreEqual(new[] { baseline }, state.ReadBaselines(job.Id).ToArray());
        Assert.AreEqual(new JobCheckpoint(2, "checkpoint-1"), state.ReadCheckpoint(job.Id));
    }

    [TestMethod]
    public void StalePlannerAndConflictingOperationCannotAdvanceCheckpoint()
    {
        using var fixture = new Fixture();
        var state = fixture.Open();
        var second = fixture.Open();
        var job = fixture.Job;
        var prior = state.ReadCheckpoint(job.Id);
        var first = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Download, "first", "rev-1", null);
        var extra = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Download, "second", "rev-2", null);
        Assert.IsTrue(state.TryQueueBatch(job.Id, prior, "one", [first]));
        Assert.IsFalse(second.TryQueueBatch(job.Id, prior, "stale", [extra]));

        var current = state.ReadCheckpoint(job.Id);
        var baseline = new FileBaseline("equal", "hash", "rev-2");
        Assert.ThrowsExactly<InvalidOperationException>(() =>
            second.TryQueueBatch(job.Id, current, "two", [extra, first with { Path = "different" }], [baseline]));
        Assert.AreEqual(current, state.ReadCheckpoint(job.Id));
        CollectionAssert.AreEqual(new[] { first }, state.ReadQueue(job.Id).ToArray());
        Assert.HasCount(0, state.ReadBaselines(job.Id));
        Assert.IsTrue(second.TryQueueBatch(job.Id, current, "two", [first, extra], [baseline]));
        Assert.AreEqual(baseline, fixture.Open().ReadBaselines(job.Id).Single());
        CollectionAssert.AreEqual(new[] { first, extra }, state.ReadQueue(job.Id).ToArray());
    }

    [TestMethod]
    public void CompletionPreservesPathOrderAndIsolatedJobs()
    {
        using var fixture = new Fixture();
        var state = fixture.Open();
        var job = fixture.Job;
        var other = job with { Id = Guid.NewGuid(), ServerId = "other-server" };
        state.RegisterJob(other);
        Assert.ThrowsExactly<InvalidOperationException>(() => state.RegisterJob(job with { ServerId = "other-server" }));

        var first = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Download, "same", "rev-1", null);
        var second = first with { Id = Guid.NewGuid(), RemoteRevision = "rev-2" };
        var unrelated = first with { Id = Guid.NewGuid(), Path = "unrelated" };
        Assert.IsTrue(state.TryQueueBatch(job.Id, state.ReadCheckpoint(job.Id), "one", [first, second, unrelated]));
        Assert.IsTrue(state.TryQueueBatch(other.Id, state.ReadCheckpoint(other.Id), "other", [first]));

        Assert.IsFalse(state.TryComplete(job.Id, second.Id, new(second.Path, "local-2", "rev-2")));
        Assert.IsTrue(state.TryComplete(job.Id, unrelated.Id, new(unrelated.Path, "local-3", "rev-1")));
        Assert.IsTrue(state.TryComplete(job.Id, first.Id, new(first.Path, "local-1", "rev-1")));
        Assert.IsTrue(state.TryComplete(job.Id, second.Id, new(second.Path, "local-2", "rev-2")));
        Assert.HasCount(0, state.ReadQueue(job.Id));
        Assert.HasCount(1, state.ReadQueue(other.Id));
        Assert.AreEqual("rev-2", state.ReadBaselines(job.Id).Single(item => item.Path == "same").RemoteRevision);
        Assert.HasCount(0, state.ReadBaselines(other.Id));
    }

    private sealed class Fixture : IDisposable
    {
        private readonly DirectoryInfo root = Directory.CreateTempSubdirectory("personal-drive-sync-");

        public JobIdentity Job { get; }

        public Fixture()
        {
            Job = new(Guid.NewGuid(), "server", "personal:1", "", Path.Combine(root.FullName, "files"));
        }

        public SqliteSyncState Open()
        {
            var state = new SqliteSyncState(Path.Combine(root.FullName, "state.sqlite"));
            state.RegisterJob(Job);
            return state;
        }

        public void Dispose() => root.Delete(recursive: true);
    }
}
