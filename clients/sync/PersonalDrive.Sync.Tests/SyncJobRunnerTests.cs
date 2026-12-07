using System.Net;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncJobRunnerTests
{
    [TestMethod]
    [DataRow(false)]
    [DataRow(true)]
    public async Task RemoteMoveUsesStableKeyAndCommitsBothPaths(bool directory)
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("The test uses the Windows rooted filesystem.");
            return;
        }
        var fixture = Directory.CreateTempSubdirectory("personal-drive-move-");
        try
        {
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            var local = fixture.CreateSubdirectory("files");
            if (directory)
                local.CreateSubdirectory("new").CreateSubdirectory("empty");
            else
                await File.WriteAllTextAsync(Path.Combine(local.FullName, "new"), "abc");
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "remote", local.FullName);
            var database = Path.Combine(fixture.FullName, "state.sqlite");
            var state = new SqliteSyncState(database);
            var roots = new SyncRootValidator(new WindowsDirectoryIdentityProvider());
            state.RegisterValidatedJob(job, roots);
            var fingerprint = directory ? "directory" : digest;
            var operation = new QueuedOperation(Guid.NewGuid(),
                directory ? SyncOperationKind.MoveRemoteDirectory : SyncOperationKind.MoveRemote,
                "old", "r1", fingerprint, "new", directory
                    ? """[{"Path":"","Fingerprint":"directory"},{"Path":"empty","Fingerprint":"directory"}]"""
                    : null);
            Assert.IsTrue(state.TryQueueBatch(job.Id, state.ReadCheckpoint(job.Id), "checkpoint", [operation],
                [new("old", fingerprint, "r1")]));
            state = new(database);
            using var client = new HttpClient(new Stub(request =>
            {
                Assert.AreEqual(HttpMethod.Post, request.Method);
                var endpoint = directory ? "storage-folder-move" : "storage-move";
                Assert.AreEqual($"/api/v1/{endpoint}/team/remote/old", request.RequestUri!.AbsolutePath);
                Assert.AreEqual("\"r1\"", request.Headers.GetValues("If-Match").Single());
                Assert.AreEqual(operation.IdempotencyKey, request.Headers.GetValues("Idempotency-Key").Single());
                var response = Json(directory ? """{"revision":"r2"}""" : $$"""{"revision":"r2","blake3":"{{digest}}","size":3}""");
                response.StatusCode = HttpStatusCode.Created;
                return response;
            }));
            var transport = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("token"));
            var result = await new SyncQueueRunner(state, roots,
                new SyncOperationExecutor(transport, new(transport), new WindowsRootedSyncFiles())).RunAsync(job, false);
            Assert.AreEqual(1, result.Completed, result.Deferred.FirstOrDefault()?.Error.Message ?? "");
            CollectionAssert.AreEquivalent(new[] { new FileBaseline("old", null, null), new FileBaseline("new", fingerprint, "r2") },
                state.ReadBaselines(job.Id).ToArray());
            Assert.HasCount(0, state.ReadQueue(job.Id));
        }
        finally { fixture.Delete(recursive: true); }
    }

    [TestMethod]
    public async Task ManualJobOnlyPublishesWhenExplicitlyStarted()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("The test uses the Windows rooted filesystem.");
            return;
        }
        var fixture = Directory.CreateTempSubdirectory("personal-drive-job-");
        try
        {
            const string digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";
            var local = fixture.CreateSubdirectory("files");
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", local.FullName);
            var state = new SqliteSyncState(Path.Combine(fixture.FullName, "state.sqlite"));
            var roots = new SyncRootValidator(new WindowsDirectoryIdentityProvider());
            state.RegisterValidatedJob(job, roots);
            var calls = 0;
            using var client = new HttpClient(new Stub(request =>
            {
                calls++;
                var target = request.RequestUri!.PathAndQuery;
                if (target.Contains("/snapshot/", StringComparison.Ordinal))
                    return Json($$"""
                        {"entries":[{"path":"file","revision":"r1","directory":false,"digest":"{{digest}}","size":3}],"journal_cursor":"cursor"}
                        """);
                if (target.EndsWith("&block=0", StringComparison.Ordinal))
                    return new HttpResponseMessage(HttpStatusCode.OK) { Content = new ByteArrayContent("abc"u8.ToArray()) };
                Assert.IsTrue(target.EndsWith("?revision=r1", StringComparison.Ordinal));
                return Json($$$"""
                    {"revision":"r1","manifest":{"version":1,"size":3,"digest":"{{{digest}}}","blocks":[{"size":3,"digest":"{{{digest}}}"}]}}
                    """);
            }));
            var transport = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("token"));
            var runner = new SyncJobRunner(new(state, TimeProvider.System),
                new(state, transport, new LocalSyncScanner(), roots),
                new(state, roots, new SyncOperationExecutor(transport, new(transport), new WindowsRootedSyncFiles())));
            var enabled = DateTimeOffset.UtcNow;
            Assert.IsNull(await runner.TryRunAsync(job, SyncDirection.DownloadOnly, JobSchedule.Manual, enabled, RunSignal.ServerHint,
                false, _ => false));
            Assert.AreEqual(0, calls);
            var result = await runner.TryRunAsync(job, SyncDirection.DownloadOnly, JobSchedule.Manual, enabled, RunSignal.SyncNow,
                false, _ => false);
            Assert.AreEqual(1, result!.Queue.Completed);
            Assert.AreEqual(3, calls);
            Assert.AreEqual("abc", await File.ReadAllTextAsync(Path.Combine(local.FullName, "file")));
            Assert.AreEqual(new FileBaseline("file", digest, "r1"), state.ReadBaselines(job.Id).Single());
        }
        finally { fixture.Delete(recursive: true); }
    }

    private static HttpResponseMessage Json(string body) => new(HttpStatusCode.OK)
    {
        Content = new StringContent(body, Encoding.UTF8, "application/json"),
    };

    private sealed class Stub(Func<HttpRequestMessage, HttpResponseMessage> handler) : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken) =>
            Task.FromResult(handler(request));
    }
}
