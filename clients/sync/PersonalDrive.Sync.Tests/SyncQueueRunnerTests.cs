using System.Net;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncQueueRunnerTests
{
    [TestMethod]
    public async Task QueueRetainsFailedWorkAndRecoversWithStableIdentity()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-queue-");
        try
        {
            var database = Path.Combine(root.FullName, "state.sqlite");
            var state = new SqliteSyncState(database);
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", root.FullName);
            var validator = new SyncRootValidator(new Identity());
            state.RegisterValidatedJob(job, validator);
            var parent = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.CreateRemoteDirectory, "folder", null, "directory");
            var child = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Upload, "folder/file", null, "child");
            var other = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Upload, "other", null, "other");
            Assert.IsTrue(state.TryQueueBatch(job.Id, state.ReadCheckpoint(job.Id), "checkpoint", [parent, child, other]));
            var attempted = new List<Guid>();
            var failure = true;
            var executor = new Executor(operation =>
            {
                attempted.Add(operation.Id);
                if (failure && operation == parent)
                    throw new SyncReadException(HttpStatusCode.ServiceUnavailable);
                return new(operation.Path, operation.LocalFingerprint, "revision");
            });
            var first = await new SyncQueueRunner(state, validator, executor).RunAsync(job, false);
            Assert.AreEqual(1, first.Completed);
            Assert.AreEqual(parent, first.Deferred.Single().Operation);
            CollectionAssert.AreEqual(new[] { parent.Id, other.Id }, attempted);
            state = new(database);
            CollectionAssert.AreEqual(new[] { parent, child }, state.ReadQueue(job.Id).ToArray());
            failure = false;
            var second = await new SyncQueueRunner(state, validator, executor).RunAsync(job, false);
            Assert.AreEqual(2, second.Completed);
            Assert.HasCount(0, state.ReadQueue(job.Id));
            Assert.HasCount(3, state.ReadBaselines(job.Id));
        }
        finally { root.Delete(recursive: true); }
    }

    private sealed class Identity : IDirectoryIdentityProvider
    {
        public IReadOnlyList<DirectoryIdentity> ReadAncestry(string path) => [new("volume", path)];
    }

    private sealed class Executor(Func<QueuedOperation, FileBaseline> run) : ISyncOperationExecutor
    {
        public Task<FileBaseline> ExecuteAsync(JobIdentity job, QueuedOperation operation, CancellationToken cancellationToken) =>
            Task.FromResult(run(operation));
    }
}
