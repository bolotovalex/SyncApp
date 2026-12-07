using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Text.Json.Serialization;

namespace PersonalDrive.Sync;

public sealed record TransferredRevision(string Revision, [property: JsonPropertyName("blake3")] string Digest, long Size);

public sealed class SyncTransferClient(SyncJournalClient transport)
{
    private const int BlockSize = 1 << 20;
    private const long UploadLimit = 64L << 20;
    private const long DownloadLimit = 64L << 30;

    public async Task<TransferredRevision> UploadAsync(string resource, string path, QueuedOperation operation,
        Stream content, CancellationToken cancellationToken = default)
    {
        ValidatePath(resource, path);
        if (!content.CanRead || !content.CanSeek || content.Length > UploadLimit)
            throw new ArgumentException("Expected a readable, seekable stream within the upload limit.", nameof(content));
        var buffer = new byte[BlockSize];
        content.Position = 0;
        var manifest = await ReadManifestAsync(content, buffer, cancellationToken).ConfigureAwait(false);
        if (manifest.Digest != operation.LocalFingerprint)
            throw new InvalidDataException("The queued upload source has changed.");

        var url = "/api/v1/sync/uploads/" + operation.IdempotencyKey;
        var input = new UploadRequest(resource, path, operation.RemoteRevision,
            operation.RemoteRevision is null ? true : null, manifest);
        using var begin = new HttpRequestMessage(HttpMethod.Put, url) { Content = JsonContent.Create(input) };
        var status = await ReadAsync<UploadStatus>(begin, cancellationToken).ConfigureAwait(false);
        if (status.Outcome is { } completed)
            return VerifyOutcome(completed, manifest);
        if (status.Pending)
            throw new SyncReadException(HttpStatusCode.ServiceUnavailable);
        if (status.Missing is null || status.Missing.Distinct().Count() != status.Missing.Length)
            throw new InvalidDataException("Invalid upload status.");
        foreach (var index in status.Missing)
        {
            if (index < 0 || index >= manifest.Blocks.Length)
                throw new InvalidDataException("Invalid missing block index.");
            var block = manifest.Blocks[index];
            content.Position = (long)index * BlockSize;
            await content.ReadExactlyAsync(buffer.AsMemory(0, block.Size), cancellationToken).ConfigureAwait(false);
            if (Digest(buffer.AsSpan(0, block.Size)) != block.Digest)
                throw new InvalidDataException("The source changed while its blocks were being uploaded.");
            using var request = new HttpRequestMessage(HttpMethod.Put, url + "/blocks/" + index.ToString(System.Globalization.CultureInfo.InvariantCulture))
            {
                Content = new ByteArrayContent(buffer, 0, block.Size),
            };
            request.Content.Headers.ContentType = new MediaTypeHeaderValue("application/octet-stream");
            using var response = await transport.SendAsync(request, cancellationToken).ConfigureAwait(false);
            Require(response, HttpStatusCode.NoContent);
        }
        using var commit = new HttpRequestMessage(HttpMethod.Post, url + "/commit");
        return VerifyOutcome(await ReadAsync<TransferredRevision>(commit, cancellationToken).ConfigureAwait(false), manifest);
    }

    // The destination is private staging. It may contain a partial download from an earlier attempt.
    public async Task<TransferredRevision> DownloadAsync(string resource, string path, string revision, Stream staging,
        CancellationToken cancellationToken = default)
    {
        ValidatePath(resource, path);
        ArgumentException.ThrowIfNullOrWhiteSpace(revision);
        if (!staging.CanRead || !staging.CanWrite || !staging.CanSeek)
            throw new ArgumentException("Download staging must be readable, writable and seekable.", nameof(staging));
        var url = "/api/v1/sync/download/" + Uri.EscapeDataString(resource) + "/" +
            string.Join('/', path.Split('/').Select(Uri.EscapeDataString)) + "?revision=" + Uri.EscapeDataString(revision);
        using var request = new HttpRequestMessage(HttpMethod.Get, url);
        var download = await ReadAsync<DownloadManifest>(request, cancellationToken).ConfigureAwait(false);
        var manifest = download.Manifest;
        if (download.Revision != revision || manifest is null || manifest.Version != 1 || manifest.Size is < 0 or > DownloadLimit ||
            !SyncJournalClient.ValidDigest(manifest.Digest) || manifest.Blocks is null ||
            manifest.Blocks.Length != (manifest.Size + BlockSize - 1) / BlockSize)
            throw new InvalidDataException("Invalid download manifest.");

        var buffer = new byte[BlockSize];
        using var hash = Blake3.Hasher.New();
        for (var index = 0; index < manifest.Blocks.Length; index++)
        {
            var offset = (long)index * BlockSize;
            var size = (int)Math.Min(BlockSize, manifest.Size - offset);
            var entry = manifest.Blocks[index];
            if (entry is null || entry.Size != size || !SyncJournalClient.ValidDigest(entry.Digest))
                throw new InvalidDataException("Invalid download block metadata.");
            var chunk = buffer.AsMemory(0, size);
            var verified = false;
            if (staging.Length >= offset + size)
            {
                staging.Position = offset;
                await staging.ReadExactlyAsync(chunk, cancellationToken).ConfigureAwait(false);
                verified = Digest(chunk.Span) == entry.Digest;
            }
            if (!verified)
            {
                using var blockRequest = new HttpRequestMessage(HttpMethod.Get,
                    url + "&block=" + index.ToString(System.Globalization.CultureInfo.InvariantCulture));
                using var response = await transport.SendAsync(blockRequest, cancellationToken).ConfigureAwait(false);
                Require(response, HttpStatusCode.OK);
                await using var body = await response.Content.ReadAsStreamAsync(cancellationToken).ConfigureAwait(false);
                await body.ReadExactlyAsync(chunk, cancellationToken).ConfigureAwait(false);
                if (await body.ReadAsync(new byte[1], cancellationToken).ConfigureAwait(false) != 0 || Digest(chunk.Span) != entry.Digest)
                    throw new InvalidDataException("The received block failed verification.");
                staging.Position = offset;
                await staging.WriteAsync(chunk, cancellationToken).ConfigureAwait(false);
            }
            hash.Update(chunk.Span);
        }
        if (hash.Finalize().ToString().ToLowerInvariant() != manifest.Digest)
            throw new InvalidDataException("The assembled download failed verification.");
        staging.SetLength(manifest.Size);
        await staging.FlushAsync(cancellationToken).ConfigureAwait(false);
        return new(revision, manifest.Digest, manifest.Size);
    }

    private async Task<T> ReadAsync<T>(HttpRequestMessage request, CancellationToken token) where T : class
    {
        using var response = await transport.SendAsync(request, token).ConfigureAwait(false);
        Require(response, HttpStatusCode.OK);
        return await response.Content.ReadFromJsonAsync<T>(token).ConfigureAwait(false)
            ?? throw new InvalidDataException("The transfer response is empty.");
    }

    private static async Task<BlockManifest> ReadManifestAsync(Stream content, byte[] buffer, CancellationToken token)
    {
        var blocks = new List<Block>();
        long length = 0;
        using var hash = Blake3.Hasher.New();
        int read;
        while ((read = await content.ReadAtLeastAsync(buffer, buffer.Length, false, token)
            .ConfigureAwait(false)) != 0)
        {
            length += read;
            if (length > UploadLimit)
                throw new InvalidDataException("The upload source grew beyond the supported size.");
            var chunk = buffer.AsSpan(0, read);
            hash.Update(chunk);
            blocks.Add(new(read, Digest(chunk)));
        }
        return new(1, length, hash.Finalize().ToString().ToLowerInvariant(), blocks.ToArray());
    }

    private static TransferredRevision VerifyOutcome(TransferredRevision revision, BlockManifest expected) =>
        string.IsNullOrWhiteSpace(revision.Revision) || revision.Size != expected.Size || revision.Digest != expected.Digest
            ? throw new InvalidDataException("The published revision does not match the queued upload.")
            : revision;

    private static string Digest(ReadOnlySpan<byte> content) => Blake3.Hasher.Hash(content).ToString().ToLowerInvariant();

    private static void Require(HttpResponseMessage response, HttpStatusCode expected)
    {
        if (response.StatusCode != expected)
            throw new SyncReadException(response.StatusCode);
    }

    private static void ValidatePath(string resource, string path)
    {
        if (!SyncJournalClient.ValidEntry(path, "transfer") ||
            !SyncJournalClient.ValidEntry(resource, "resource") || resource.Contains('/'))
            throw new ArgumentException("Invalid transfer resource or path.");
    }

    private sealed record Block(int Size, string Digest);
    private sealed record BlockManifest(int Version, long Size, string Digest, Block[] Blocks);
    private sealed record UploadStatus(int[]? Missing, bool Pending, TransferredRevision? Outcome);
    private sealed record DownloadManifest(string Revision, BlockManifest? Manifest);
    private sealed record UploadRequest(string Resource, string Path,
        [property: JsonPropertyName("expected_revision"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] string? ExpectedRevision,
        [property: JsonPropertyName("expected_absent"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] bool? ExpectedAbsent,
        BlockManifest Manifest);
}
