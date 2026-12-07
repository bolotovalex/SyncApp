using System.Net;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncPlanningRunTests
{
    [TestMethod]
    public async Task ExplicitConflictChoiceUsesPersistedObservedPreconditions()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-choice-");
        try
        {
            var db = Path.Combine(root.FullName, "state.sqlite");
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", "root");
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            using var client = new HttpClient(new Stub([
                ("/snapshot/", HttpStatusCode.OK, $$"""
                    {"entries":[{"path":"file","revision":"server-rev","directory":false,"digest":"{{digest}}","size":3}],"journal_cursor":"initial"}
                    """),
            ]));
            var server = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("token"));
            var state = new SqliteSyncState(db);
            var run = new SyncPlanningRun(state, server, new FixedScanner(), new SyncRootValidator(new Identity()));
            await run.PrepareAsync(job, SyncDirection.UploadOnly, true, _ => false);
            state = new(db);
            var conflict = state.ReadConflicts(job.Id).Single();
            Assert.IsFalse(state.TryResolveConflict(job.Id, conflict with { Local = new("file", false, "stale") }, ConflictChoice.Local));
            Assert.IsTrue(state.TryResolveConflict(job.Id, conflict, ConflictChoice.Local));
            var op = state.ReadQueue(job.Id).Single();
            Assert.AreEqual(SyncOperationKind.Upload, op.Kind);
            Assert.AreEqual("server-rev", op.RemoteRevision);
            Assert.AreEqual("local-digest", op.LocalFingerprint);
            Assert.HasCount(0, state.ReadConflicts(job.Id));
        }
        finally { root.Delete(recursive: true); }
    }

    [TestMethod]
    public async Task ReplaysAfterRestartAndRebuildsAfterExpiry()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-replay-");
        try
        {
            var db = Path.Combine(root.FullName, "state.sqlite");
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", "root");
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            using var client = new HttpClient(new Stub([
                ("/snapshot/", HttpStatusCode.OK, """{"entries":[],"journal_cursor":"initial"}"""),
                ("cursor=initial", HttpStatusCode.OK, $$"""
                    {"entries":[{"kind":"upsert","path":"new","revision":"r1","directory":false,"digest":"{{digest}}","size":3}],"next":"replayed","has_more":false}
                    """),
                ("cursor=replayed", HttpStatusCode.Gone, ""),
                ("/snapshot/", HttpStatusCode.OK, """{"entries":[],"journal_cursor":"renewed"}"""),
            ]));
            var server = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("token"));
            var roots = new SyncRootValidator(new Identity());
            static bool Excluded(string _) => false;
            var state = new SqliteSyncState(db);
            var first = await new SyncPlanningRun(state, server, new EmptyScanner(), roots)
                .PrepareAsync(job, SyncDirection.TwoWay, true, Excluded);
            Assert.HasCount(0, first!.Operations);
            state = new(db);
            var resumed = new SyncPlanningRun(state, server, new EmptyScanner(), roots);
            var change = await resumed.PrepareAsync(job, SyncDirection.TwoWay, true, Excluded);
            var queued = change!.Operations.Single();
            Assert.AreEqual("r1", queued.RemoteRevision);
            Assert.AreEqual("replayed", state.ReadCheckpoint(job.Id).JournalCursor);
            var oldUpload = new QueuedOperation(Guid.NewGuid(), SyncOperationKind.Upload, "local-file", null, digest);
            Assert.IsTrue(state.TryQueueBatch(job.Id, state.ReadCheckpoint(job.Id), "replayed", [oldUpload]));
            var refreshed = await resumed.PrepareAsync(job, SyncDirection.TwoWay, true, Excluded);
            Assert.HasCount(0, refreshed!.Operations);
            state = new(db);
            CollectionAssert.AreEqual(new[] { queued, oldUpload with { NeedsReview = true } }, state.ReadQueue(job.Id).ToArray());
            Assert.AreEqual("renewed", state.ReadCheckpoint(job.Id).JournalCursor);
            Assert.IsFalse(state.TryDiscardHeldOperation(job.Id, queued.Id));
            Assert.IsTrue(state.TryDiscardHeldOperation(job.Id, oldUpload.Id));
            Assert.AreEqual(queued, state.ReadQueue(job.Id).Single());
        }
        finally { root.Delete(recursive: true); }
    }

    private sealed class Identity : IDirectoryIdentityProvider
    {
        public IReadOnlyList<DirectoryIdentity> ReadAncestry(string path) => [new("volume", path)];
    }

    private sealed class EmptyScanner : ILocalSyncScanner
    {
        public Task<LocalScan> ScanAsync(string root, Func<string, bool> excluded, CancellationToken cancellationToken) =>
            Task.FromResult(new LocalScan([], []));
    }

    private sealed class FixedScanner : ILocalSyncScanner
    {
        public Task<LocalScan> ScanAsync(string root, Func<string, bool> excluded, CancellationToken cancellationToken) =>
            Task.FromResult(new LocalScan([new("file", false, "local-digest")], []));
    }

    private sealed class Stub(IEnumerable<(string Target, HttpStatusCode Status, string Body)> script) : HttpMessageHandler
    {
        private readonly Queue<(string Target, HttpStatusCode Status, string Body)> replies = new(script);

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            var next = replies.Dequeue();
            StringAssert.Contains(request.RequestUri!.PathAndQuery, next.Target);
            return Task.FromResult(new HttpResponseMessage(next.Status)
            {
                Content = new StringContent(next.Body, Encoding.UTF8, "application/json"),
            });
        }
    }
}
