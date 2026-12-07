using System.Net;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncJobRunnerTests
{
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
