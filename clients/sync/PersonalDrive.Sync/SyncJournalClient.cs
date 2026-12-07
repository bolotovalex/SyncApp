using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Net.WebSockets;
using System.Text.Json.Serialization;

namespace PersonalDrive.Sync;

public sealed record SnapshotEntry(string Path, string Revision, [property: JsonRequired] bool Directory, string? Digest, long? Size)
{
    [JsonIgnore]
    internal bool RevisionStale { get; init; }
}

public sealed record SnapshotPage(
    IReadOnlyList<SnapshotEntry> Entries,
    string? Next,
    [property: JsonPropertyName("journal_cursor")] string? JournalCursor);

public sealed record JournalEntry(string Path, string Revision, [property: JsonRequired] bool Directory, string Kind,
    string? Digest = null, long? Size = null);

public sealed record JournalPage(
    IReadOnlyList<JournalEntry> Entries,
    string Next,
    [property: JsonRequired, JsonPropertyName("has_more")] bool HasMore);

public sealed class SyncReadException : HttpRequestException
{
    public SyncReadException(HttpStatusCode status)
        : base($"The synchronization server returned HTTP {(int)status}.", null, status)
    {
    }

    public bool RequiresNewSnapshot => StatusCode is HttpStatusCode.Conflict or HttpStatusCode.Gone;
}

public sealed class SyncJournalClient
{
    private readonly HttpClient client;
    private readonly Uri server;
    private readonly Func<CancellationToken, ValueTask<string>> bearerToken;

    public SyncJournalClient(HttpClient client, Uri server, Func<CancellationToken, ValueTask<string>> bearerToken)
    {
        ArgumentNullException.ThrowIfNull(client);
        ArgumentNullException.ThrowIfNull(server);
        ArgumentNullException.ThrowIfNull(bearerToken);
        if (!server.IsAbsoluteUri || server.Scheme != Uri.UriSchemeHttps || server.UserInfo.Length != 0 ||
            server.AbsolutePath != "/" || server.Query.Length != 0 || server.Fragment.Length != 0)
            throw new ArgumentException("The server must be an HTTPS origin.", nameof(server));
        this.client = client;
        this.server = server;
        this.bearerToken = bearerToken;
    }

    public async Task<SnapshotPage> ReadSnapshotPageAsync(string resource, string? cursor = null, int limit = 100,
        CancellationToken cancellationToken = default)
    {
        var page = await ReadAsync<SnapshotPage>("snapshot", resource, cursor, limit, cancellationToken).ConfigureAwait(false);
        if (page.Entries is null || page.Entries.Count > limit ||
            ((page.Next is null) == (page.JournalCursor is null)) || page.Next == "" || page.JournalCursor == "" ||
            (page.Next is not null && (page.Entries.Count == 0 || page.Next == cursor)) ||
            page.Entries.Any(entry => entry is null || !ValidEntry(entry.Path, entry.Revision) ||
                (entry.Directory ? entry.Digest is not null || entry.Size is not null : !ValidDigest(entry.Digest) || entry.Size is null or < 0)))
            throw new InvalidDataException("Invalid snapshot page.");
        return page;
    }

    public async Task<JournalPage> ReadJournalPageAsync(string resource, string cursor, int limit = 100,
        CancellationToken cancellationToken = default)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(cursor);
        var page = await ReadAsync<JournalPage>("journal", resource, cursor, limit, cancellationToken).ConfigureAwait(false);
        if (page.Entries is null || page.Entries.Count > limit || string.IsNullOrEmpty(page.Next) ||
            (page.HasMore && (page.Entries.Count == 0 || page.Next == cursor)) ||
            page.Entries.Any(entry => entry is null || !ValidEntry(entry.Path, entry.Revision) || entry.Kind is not ("upsert" or "delete") ||
                ((entry.Digest is not null || entry.Size is not null) &&
                    (entry.Kind != "upsert" || entry.Directory || !ValidDigest(entry.Digest) || entry.Size is null or < 0))))
            throw new InvalidDataException("Invalid journal page.");
        return page;
    }

    private async Task<T> ReadAsync<T>(string endpoint, string resource, string? cursor, int limit,
        CancellationToken cancellationToken) where T : class
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(resource);
        if (resource is "." or ".." || resource.Contains('/') || resource.Contains('\\'))
            throw new ArgumentException("Invalid resource identifier.", nameof(resource));
        ArgumentOutOfRangeException.ThrowIfLessThan(limit, 1);
        ArgumentOutOfRangeException.ThrowIfGreaterThan(limit, 500);
        if (cursor is not null)
            ArgumentException.ThrowIfNullOrWhiteSpace(cursor);
        var requestPath = FormattableString.Invariant($"/api/v1/sync/{endpoint}/{Uri.EscapeDataString(resource)}?limit={limit}");
        if (cursor is not null)
            requestPath += "&cursor=" + Uri.EscapeDataString(cursor);

        using var request = new HttpRequestMessage(HttpMethod.Get, requestPath);
        using var response = await SendAsync(request, cancellationToken).ConfigureAwait(false);
        if (response.StatusCode != HttpStatusCode.OK)
            throw new SyncReadException(response.StatusCode);
        return await response.Content.ReadFromJsonAsync<T>(cancellationToken).ConfigureAwait(false)
            ?? throw new InvalidDataException("The synchronization response is empty.");
    }

    internal async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
    {
        request.RequestUri = new Uri(server, request.RequestUri!);
        var token = await bearerToken(cancellationToken).ConfigureAwait(false);
        ArgumentException.ThrowIfNullOrWhiteSpace(token);
        request.Headers.Authorization = new AuthenticationHeaderValue("Bearer", token);
        return await client.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, cancellationToken).ConfigureAwait(false);
    }

    internal async Task<WebSocket> ConnectEventsAsync(string resource, CancellationToken cancellationToken)
    {
        if (!ValidEntry(resource, "resource") || resource.Contains('/'))
            throw new ArgumentException("Invalid WebSocket resource.", nameof(resource));
        var uri = new UriBuilder(server)
        {
            Scheme = "wss",
            Path = "/api/v1/sync/events/" + Uri.EscapeDataString(resource),
        }.Uri;
        var token = await bearerToken(cancellationToken).ConfigureAwait(false);
        ArgumentException.ThrowIfNullOrWhiteSpace(token);
        var socket = new ClientWebSocket();
        socket.Options.CollectHttpResponseDetails = true;
        socket.Options.SetRequestHeader("Authorization", new AuthenticationHeaderValue("Bearer", token).ToString());
        try
        {
            await socket.ConnectAsync(uri, client, cancellationToken).ConfigureAwait(false);
            return socket;
        }
        catch (WebSocketException) when (socket.HttpStatusCode is HttpStatusCode.Unauthorized or HttpStatusCode.Forbidden)
        {
            var status = socket.HttpStatusCode;
            socket.Dispose();
            throw new SyncReadException(status);
        }
        catch
        {
            socket.Dispose();
            throw;
        }
    }

    internal static bool ValidEntry(string? path, string? revision) =>
        !string.IsNullOrWhiteSpace(revision) && !string.IsNullOrEmpty(path) &&
        !path.Contains('\\') && !path.Contains('\0') &&
        path.Split('/').All(component => component is not ("" or "." or ".."));

    internal static bool ValidDigest(string? digest) =>
        digest is { Length: 64 } && digest.All(character => character is >= '0' and <= '9' or >= 'a' and <= 'f');
}
