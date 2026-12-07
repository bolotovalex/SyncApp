using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Net.Security;
using System.Security.Cryptography.X509Certificates;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class RealServerSyncTests
{
    [TestMethod]
    [TestCategory("RealServer")]
    public async Task TwoWindowsClientsMoveCompleteTreeThroughRealServer()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("The acceptance test uses the Windows filesystem.");
            return;
        }
        var endpoint = Environment.GetEnvironmentVariable("PERSONAL_DRIVE_ACCEPTANCE_URL");
        var firstToken = Environment.GetEnvironmentVariable("PERSONAL_DRIVE_ACCEPTANCE_TOKEN_A");
        var secondToken = Environment.GetEnvironmentVariable("PERSONAL_DRIVE_ACCEPTANCE_TOKEN_B");
        var administratorPassword = Environment.GetEnvironmentVariable("PERSONAL_DRIVE_ACCEPTANCE_PASSWORD");
        if (endpoint is null || ((firstToken is null || secondToken is null) && administratorPassword is null))
        {
            Assert.Inconclusive("Set the acceptance URL and two device tokens for a disposable server.");
            return;
        }
        var server = new Uri(endpoint);
        if (server.Scheme != Uri.UriSchemeHttps || !server.IsLoopback)
            Assert.Fail("Acceptance requires a disposable HTTPS loopback server.");
        const string resource = "acceptance";
        var remoteRoot = "run-" + Guid.NewGuid().ToString("N");
        var authority = Environment.GetEnvironmentVariable("PERSONAL_DRIVE_ACCEPTANCE_CA");
        using var certificate = authority is null ? null : X509Certificate2.CreateFromPem(File.ReadAllText(authority));
        using var handler = new HttpClientHandler { AllowAutoRedirect = false };
        if (certificate is not null)
        {
            handler.ServerCertificateCustomValidationCallback = (_, peer, _, errors) =>
            {
                if (peer is null || (errors & ~SslPolicyErrors.RemoteCertificateChainErrors) != 0)
                    return false;
                using var chain = new X509Chain();
                chain.ChainPolicy.TrustMode = X509ChainTrustMode.CustomRootTrust;
                chain.ChainPolicy.CustomTrustStore.Add(certificate);
                chain.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
                return chain.Build(peer);
            };
        }
        using var http = new HttpClient(handler);
        if (administratorPassword is not null)
        {
            firstToken = await Login("acceptance first");
            secondToken = await Login("acceptance second");
            using var grant = new HttpRequestMessage(HttpMethod.Put, new Uri(server, $"/api/v1/grants/{resource}"))
            {
                Content = JsonContent.Create(new { user_id = 1, permission = 3 }),
            };
            grant.Headers.Authorization = new AuthenticationHeaderValue("Bearer", firstToken);
            using var granted = await http.SendAsync(grant);
            Assert.AreEqual(HttpStatusCode.NoContent, granted.StatusCode);
        }
        Assert.IsNotNull(firstToken);
        Assert.IsNotNull(secondToken);
        Assert.AreNotEqual(firstToken, secondToken);
        using var create = new HttpRequestMessage(HttpMethod.Put, new Uri(server, $"/api/v1/storage-folders/{resource}/{remoteRoot}"));
        create.Headers.Authorization = new AuthenticationHeaderValue("Bearer", firstToken);
        create.Headers.Add("If-None-Match", "*");
        using var created = await http.SendAsync(create);
        Assert.AreEqual(HttpStatusCode.Created, created.StatusCode, "Provision a writable shared resource named acceptance.");

        var temporary = Directory.CreateTempSubdirectory("personal-drive-two-clients-");
        try
        {
            var first = temporary.CreateSubdirectory("first");
            var second = temporary.CreateSubdirectory("second");
            var tree = first.CreateSubdirectory("old");
            tree.CreateSubdirectory("empty");
            await File.WriteAllTextAsync(Path.Combine(tree.FullName, "note"), "two clients");
            var clientA = new JobIdentity(Guid.NewGuid(), "acceptance-server", resource, remoteRoot, first.FullName);
            var clientB = new JobIdentity(Guid.NewGuid(), "acceptance-server", resource, remoteRoot, second.FullName);
            var roots = new SyncRootValidator(new WindowsDirectoryIdentityProvider());
            var enabled = DateTimeOffset.UtcNow;

            async Task<JobRunResult> Run(JobIdentity job, string token, string database, SyncDirection direction)
            {
                var state = new SqliteSyncState(Path.Combine(temporary.FullName, database));
                state.RegisterValidatedJob(job, roots);
                var protocol = new SyncJournalClient(http, server, _ => ValueTask.FromResult(token));
                var runner = new SyncJobRunner(new(state, TimeProvider.System),
                    new(state, protocol, new LocalSyncScanner(), roots),
                    new(state, roots, new SyncOperationExecutor(protocol, new(protocol), new WindowsRootedSyncFiles())));
                var result = await runner.TryRunAsync(job, direction, JobSchedule.Manual, enabled, RunSignal.SyncNow, false, _ => false);
                Assert.IsNotNull(result);
                Assert.HasCount(0, result.Queue.Deferred, string.Join("; ", result.Queue.Deferred.Select(item => item.Error.Message)));
                return result;
            }

            await Run(clientA, firstToken, "first.sqlite", SyncDirection.UploadOnly);
            await Run(clientA, firstToken, "first.sqlite", SyncDirection.UploadOnly);
            await Run(clientB, secondToken, "second.sqlite", SyncDirection.DownloadOnly);
            Assert.AreEqual("two clients", await File.ReadAllTextAsync(Path.Combine(second.FullName, "old", "note")));
            Directory.Move(tree.FullName, Path.Combine(first.FullName, "new"));
            var outbound = await Run(clientA, firstToken, "first.sqlite", SyncDirection.UploadOnly);
            Assert.AreEqual(SyncOperationKind.MoveRemoteDirectory, outbound.Plan.Operations.Single().Kind);
            var inbound = await Run(clientB, secondToken, "second.sqlite", SyncDirection.DownloadOnly);
            Assert.AreEqual(SyncOperationKind.MoveLocalDirectory, inbound.Plan.Operations.Single().Kind);
            Assert.IsFalse(Directory.Exists(Path.Combine(second.FullName, "old")));
            Assert.IsTrue(Directory.Exists(Path.Combine(second.FullName, "new", "empty")));
            Assert.AreEqual("two clients", await File.ReadAllTextAsync(Path.Combine(second.FullName, "new", "note")));
        }
        finally { temporary.Delete(recursive: true); }

        async Task<string> Login(string device)
        {
            using var response = await http.PostAsJsonAsync(new Uri(server, "/api/v1/auth/login"),
                new { username = "admin", password = administratorPassword, device });
            Assert.AreEqual(HttpStatusCode.Created, response.StatusCode);
            var session = await response.Content.ReadFromJsonAsync<Session>();
            Assert.IsNotNull(session);
            return session.Token;
        }
    }

    private sealed record Session(string Token);
}
