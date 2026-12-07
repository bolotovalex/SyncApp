using System.Net;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncTransferClientTests
{
    private const string Digest = "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85";

    [TestMethod]
    public async Task UploadResendsMissingBlockAndReusesCommittedOutcome()
    {
        var id = Guid.NewGuid();
        var operation = new QueuedOperation(id, SyncOperationKind.Upload, "file", null, Digest);
        var upload = "/api/v1/sync/uploads/" + id.ToString("N");
        var outcome = $$"""{"revision":"r1","digest":"{{Digest}}","size":3}""";
        var calls = 0;
        using var client = new HttpClient(new Stub(async request =>
        {
            calls++;
            var path = request.RequestUri!.AbsolutePath;
            if (path == upload)
            {
                var input = await request.Content!.ReadAsStringAsync();
                StringAssert.Contains(input, "\"expected_absent\":true");
                StringAssert.Contains(input, Digest);
                return Json(calls == 1 ? """{"missing":[0],"pending":false}""" : $$"""{"outcome":{{outcome}}}""");
            }
            if (path == upload + "/blocks/0")
            {
                Assert.AreEqual("abc", await request.Content!.ReadAsStringAsync());
                return new(HttpStatusCode.NoContent);
            }
            Assert.AreEqual(upload + "/commit", path);
            return Json(outcome);
        }));
        var transfer = Create(client);
        using var bytes = new MemoryStream("abc"u8.ToArray());
        var first = await transfer.UploadAsync("team", "file", operation, bytes);
        Assert.AreEqual(first, await transfer.UploadAsync("team", "file", operation, bytes));
        Assert.AreEqual(4, calls);
    }

    [TestMethod]
    public async Task DownloadRejectsCorruptBlocksAndResumesVerifiedStaging()
    {
        var corrupt = true;
        var blocks = 0;
        using var client = new HttpClient(new Stub(request =>
        {
            Assert.IsTrue(request.RequestUri!.Query.Contains("revision=r1", StringComparison.Ordinal));
            if (!request.RequestUri.Query.Contains("block=", StringComparison.Ordinal))
                return Task.FromResult(Json($$$"""
                    {"revision":"r1","manifest":{"version":1,"size":3,"digest":"{{{Digest}}}","blocks":[{"size":3,"digest":"{{{Digest}}}"}]}}
                    """));
            blocks++;
            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new ByteArrayContent(Encoding.ASCII.GetBytes(corrupt ? "bad" : "abc")),
            });
        }));
        var transfer = Create(client);
        using var stage = new MemoryStream();
        await Assert.ThrowsExactlyAsync<InvalidDataException>(() => transfer.DownloadAsync("team", "file", "r1", stage));
        Assert.AreEqual(0L, stage.Length);
        corrupt = false;
        var downloaded = await transfer.DownloadAsync("team", "file", "r1", stage);
        Assert.AreEqual(Digest, downloaded.Digest);
        await transfer.DownloadAsync("team", "file", "r1", stage);
        Assert.AreEqual(2, blocks);
        Assert.AreEqual("abc", Encoding.ASCII.GetString(stage.ToArray()));
    }

    private static SyncTransferClient Create(HttpClient client) =>
        new(new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("token")));

    private static HttpResponseMessage Json(string body) => new(HttpStatusCode.OK)
    {
        Content = new StringContent(body, Encoding.UTF8, "application/json"),
    };

    private sealed class Stub(Func<HttpRequestMessage, Task<HttpResponseMessage>> send) : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken) => send(request);
    }
}
