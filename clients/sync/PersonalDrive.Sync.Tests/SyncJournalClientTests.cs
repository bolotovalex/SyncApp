using System.Net;
using System.Net.Http.Headers;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncJournalClientTests
{
    [TestMethod]
    public async Task SnapshotAndJournalUseM3PathsAndOpaqueCursors()
    {
        var responses = new Queue<HttpResponseMessage>([
            Json("""{"entries":[{"path":"folder","revision":"r1","directory":true}],"next":"a+b"}"""),
            Json("""{"entries":[],"journal_cursor":"cursor/1"}"""),
            Json("""{"entries":[{"path":"folder","revision":"r1","directory":true,"kind":"delete"}],"next":"cursor/2","has_more":false}"""),
        ]);
        var paths = new List<string>();
        using var client = new HttpClient(new Stub(request =>
        {
            Assert.AreEqual(new AuthenticationHeaderValue("Bearer", "test-token"), request.Headers.Authorization);
            Assert.AreEqual("sync.example", request.RequestUri!.Host);
            paths.Add(request.RequestUri.PathAndQuery);
            return responses.Dequeue();
        }));
        var sync = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("test-token"));

        var first = await sync.ReadSnapshotPageAsync("personal:1", limit: 1);
        Assert.AreEqual("folder", first.Entries.Single().Path);
        var last = await sync.ReadSnapshotPageAsync("personal:1", first.Next, limit: 1);
        Assert.AreEqual("cursor/1", last.JournalCursor);
        var journal = await sync.ReadJournalPageAsync("personal:1", last.JournalCursor!, limit: 1);
        Assert.AreEqual("delete", journal.Entries.Single().Kind);
        Assert.AreEqual("cursor/2", journal.Next);
        CollectionAssert.AreEqual(new[]
        {
            "/api/v1/sync/snapshot/personal%3A1?limit=1",
            "/api/v1/sync/snapshot/personal%3A1?limit=1&cursor=a%2Bb",
            "/api/v1/sync/journal/personal%3A1?limit=1&cursor=cursor%2F1",
        }, paths);
    }

    [TestMethod]
    [DataRow(HttpStatusCode.Gone, true)]
    [DataRow(HttpStatusCode.Conflict, true)]
    [DataRow(HttpStatusCode.Forbidden, false)]
    public async Task SnapshotRecoveryIsDistinctFromPermissionFailure(HttpStatusCode status, bool recover)
    {
        using var client = new HttpClient(new Stub(_ => new(status)));
        var sync = new SyncJournalClient(client, new("https://sync.example"), _ => ValueTask.FromResult("test-token"));
        var failure = await Assert.ThrowsExactlyAsync<SyncReadException>(() => sync.ReadJournalPageAsync("team", "old"));
        Assert.AreEqual(status, failure.StatusCode);
        Assert.AreEqual(recover, failure.RequiresNewSnapshot);
    }

    [TestMethod]
    public async Task UnsafeIncomingPathsAndNonHttpsOriginsAreRejected()
    {
        using var client = new HttpClient(new Stub(_ => Json("""
            {"entries":[{"path":"folder/../outside","revision":"r1","directory":true}],"journal_cursor":"sealed"}
            """)));
        static ValueTask<string> Token(CancellationToken _) => ValueTask.FromResult("test-token");
        Assert.ThrowsExactly<ArgumentException>(() => new SyncJournalClient(client, new("http://sync.example"), Token));
        var sync = new SyncJournalClient(client, new("https://sync.example"), Token);
        await Assert.ThrowsExactlyAsync<InvalidDataException>(() => sync.ReadSnapshotPageAsync("team"));
    }

    private static HttpResponseMessage Json(string body) => new(HttpStatusCode.OK)
    {
        Content = new StringContent(body, Encoding.UTF8, "application/json"),
    };

    private sealed class Stub(Func<HttpRequestMessage, HttpResponseMessage> send) : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken) =>
            Task.FromResult(send(request));
    }
}
