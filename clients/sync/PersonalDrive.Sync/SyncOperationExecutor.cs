using System.Net;
using System.Net.Http.Json;

namespace PersonalDrive.Sync;

public interface IRootedSyncFiles
{
    Task VerifyAsync(JobIdentity job, string path, string? expectedFingerprint, CancellationToken cancellationToken);
    Task MoveAsync(JobIdentity job, string source, string destination, string expectedFingerprint, CancellationToken cancellationToken);
    Task VerifyTreeAsync(JobIdentity job, string path, string manifest, CancellationToken cancellationToken);
    Task MoveTreeAsync(JobIdentity job, string source, string destination, string manifest, CancellationToken cancellationToken);
    Task DeleteTreeAsync(JobIdentity job, Guid operation, string path, string manifest, CancellationToken cancellationToken);
    Task<Stream> OpenReadAsync(JobIdentity job, string path, CancellationToken cancellationToken);
    Task<Stream> OpenDownloadStagingAsync(JobIdentity job, Guid operation, CancellationToken cancellationToken);
    Task PublishDownloadAsync(JobIdentity job, Guid operation, string path, string? expectedFingerprint,
        string downloadedFingerprint, CancellationToken cancellationToken);
    Task PreserveConflictAsync(JobIdentity job, Guid operation, string path, string expectedFingerprint,
        CancellationToken cancellationToken);
    Task CreateDirectoryAsync(JobIdentity job, Guid operation, string path, CancellationToken cancellationToken);
    Task DeleteAsync(JobIdentity job, Guid operation, string path, string expectedFingerprint, bool directory,
        CancellationToken cancellationToken);
}

public sealed class SyncOperationExecutor(SyncJournalClient transport, SyncTransferClient transfers, IRootedSyncFiles files)
    : ISyncOperationExecutor
{
    public async Task<FileBaseline> ExecuteAsync(JobIdentity job, QueuedOperation operation, CancellationToken cancellationToken)
    {
        var path = operation.Path;
        var remotePath = job.RemoteRoot.Length == 0 ? path : job.RemoteRoot + "/" + path;
        if (!SyncJournalClient.ValidEntry(path, "operation") || !SyncJournalClient.ValidEntry(remotePath, "operation") ||
            !SyncJournalClient.ValidEntry(job.Resource, "resource") || job.Resource.Contains('/'))
            throw new InvalidDataException("Invalid synchronization target.");
        var revision = operation.RemoteRevision;
        var fingerprint = operation.LocalFingerprint;
        switch (operation.Kind)
        {
            case SyncOperationKind.Upload:
                await using (var source = await files.OpenReadAsync(job, path, cancellationToken).ConfigureAwait(false))
                {
                    var uploaded = await transfers.UploadAsync(job.Resource, remotePath, operation, source, cancellationToken)
                        .ConfigureAwait(false);
                    return new(path, uploaded.Digest, uploaded.Revision);
                }
            case SyncOperationKind.Download:
            case SyncOperationKind.KeepBothDownload:
                TransferredRevision download;
                await using (var stage = await files.OpenDownloadStagingAsync(job, operation.Id, cancellationToken).ConfigureAwait(false))
                {
                    download = await transfers.DownloadAsync(job.Resource, remotePath, Require(revision), stage, cancellationToken)
                        .ConfigureAwait(false);
                    if (stage is FileStream file)
                        file.Flush(flushToDisk: true);
                }
                await files.PublishDownloadAsync(job, operation.Id, path, fingerprint, download.Digest, cancellationToken).ConfigureAwait(false);
                if (operation.Kind == SyncOperationKind.KeepBothDownload)
                    await files.PreserveConflictAsync(job, operation.Id, path, Require(fingerprint), cancellationToken).ConfigureAwait(false);
                return new(path, download.Digest, download.Revision);
            case SyncOperationKind.CreateLocalDirectory:
                await files.CreateDirectoryAsync(job, operation.Id, path, cancellationToken).ConfigureAwait(false);
                return new(path, "directory", Require(revision));
            case SyncOperationKind.DeleteLocal:
            case SyncOperationKind.DeleteLocalDirectory:
                if (operation.Kind == SyncOperationKind.DeleteLocalDirectory && operation.TreeManifest is { } tree)
                    await files.DeleteTreeAsync(job, operation.Id, path, tree, cancellationToken).ConfigureAwait(false);
                else
                    await files.DeleteAsync(job, operation.Id, path, Require(fingerprint),
                        operation.Kind == SyncOperationKind.DeleteLocalDirectory, cancellationToken).ConfigureAwait(false);
                return new(path, null, null);
            case SyncOperationKind.CreateRemoteDirectory:
                await files.VerifyAsync(job, path, fingerprint, cancellationToken).ConfigureAwait(false);
                return new(path, Require(fingerprint), await ChangeRemoteAsync(job, remotePath, operation, true, true, cancellationToken)
                    .ConfigureAwait(false));
            case SyncOperationKind.DeleteRemote:
            case SyncOperationKind.DeleteRemoteDirectory:
                await files.VerifyAsync(job, path, null, cancellationToken).ConfigureAwait(false);
                await ChangeRemoteAsync(job, remotePath, operation, false, operation.Kind == SyncOperationKind.DeleteRemoteDirectory,
                    cancellationToken).ConfigureAwait(false);
                return new(path, null, null);
            case SyncOperationKind.MoveRemote:
                var destination = Require(operation.DestinationPath);
                var destinationRemote = job.RemoteRoot.Length == 0 ? destination : job.RemoteRoot + "/" + destination;
                if (!SyncJournalClient.ValidEntry(destinationRemote, "move") || !SyncJournalClient.ValidEntry(destination, "move"))
                    throw new InvalidDataException("Invalid synchronization move destination.");
                await files.VerifyAsync(job, path, null, cancellationToken).ConfigureAwait(false);
                await files.VerifyAsync(job, destination, Require(fingerprint), cancellationToken).ConfigureAwait(false);
                var moved = await MoveRemoteAsync(job, remotePath, destinationRemote, operation, cancellationToken).ConfigureAwait(false);
                if (moved.Digest != fingerprint)
                    throw new InvalidDataException("The moved revision does not match the observed contents.");
                return new(destination, fingerprint, Require(moved.Revision));
            case SyncOperationKind.MoveLocal:
                var localDestination = Require(operation.DestinationPath);
                var expected = Require(fingerprint);
                var destinationRevision = Require(revision);
                await files.MoveAsync(job, path, localDestination, expected, cancellationToken).ConfigureAwait(false);
                return new(localDestination, expected, destinationRevision);
            case SyncOperationKind.MoveRemoteDirectory:
                var target = Require(operation.DestinationPath);
                var serverTarget = job.RemoteRoot.Length == 0 ? target : job.RemoteRoot + "/" + target;
                await files.VerifyAsync(job, path, null, cancellationToken).ConfigureAwait(false);
                await files.VerifyTreeAsync(job, target, Require(operation.TreeManifest), cancellationToken).ConfigureAwait(false);
                using (var request = CreateMoveRequest(job, remotePath, serverTarget, operation, directory: true))
                using (var response = await transport.SendAsync(request, cancellationToken).ConfigureAwait(false))
                {
                    if (response.StatusCode != HttpStatusCode.Created)
                        throw new SyncReadException(response.StatusCode);
                    var folder = await response.Content.ReadFromJsonAsync<FolderRevision>(cancellationToken).ConfigureAwait(false);
                    return new(target, "directory", Require(folder?.Revision));
                }
            case SyncOperationKind.MoveLocalDirectory:
                var localTarget = Require(operation.DestinationPath);
                await files.MoveTreeAsync(job, path, localTarget, Require(operation.TreeManifest), cancellationToken).ConfigureAwait(false);
                return new(localTarget, "directory", Require(revision));
            default:
                throw new InvalidOperationException("Unknown synchronization operation.");
        }
    }

    private async Task<TransferredRevision> MoveRemoteAsync(JobIdentity job, string source, string destination,
        QueuedOperation operation, CancellationToken token)
    {
        using var request = CreateMoveRequest(job, source, destination, operation, directory: false);
        using var response = await transport.SendAsync(request, token).ConfigureAwait(false);
        if (response.StatusCode != HttpStatusCode.Created)
            throw new SyncReadException(response.StatusCode);
        return await response.Content.ReadFromJsonAsync<TransferredRevision>(token).ConfigureAwait(false)
            ?? throw new InvalidDataException("The move response is empty.");
    }

    private static HttpRequestMessage CreateMoveRequest(JobIdentity job, string source, string destination,
        QueuedOperation operation, bool directory)
    {
        if (!SyncJournalClient.ValidEntry(destination, "move"))
            throw new InvalidDataException("Invalid synchronization move destination.");
        var target = (directory ? "/api/v1/storage-folder-move/" : "/api/v1/storage-move/") + Uri.EscapeDataString(job.Resource) + "/" +
            string.Join('/', source.Split('/').Select(Uri.EscapeDataString));
        var request = new HttpRequestMessage(HttpMethod.Post, target)
        {
            Content = JsonContent.Create(new
            {
                destination_resource = job.Resource,
                destination_path = destination,
                destination_absent = true,
            }),
        };
        request.Headers.Add("Idempotency-Key", operation.IdempotencyKey);
        request.Headers.Add("If-Match", new System.Net.Http.Headers.EntityTagHeaderValue("\"" + Require(operation.RemoteRevision) + "\"").ToString());
        return request;
    }

    private async Task<string?> ChangeRemoteAsync(JobIdentity job, string path, QueuedOperation operation, bool create,
        bool directory, CancellationToken token)
    {
        var endpoint = directory ? "storage-folders" : "storage";
        var target = "/api/v1/" + endpoint + "/" + Uri.EscapeDataString(job.Resource) + "/" +
            string.Join('/', path.Split('/').Select(Uri.EscapeDataString));
        if (!create && directory && operation.TreeManifest is not null)
            target += "?recursive=true";
        using var request = new HttpRequestMessage(create ? HttpMethod.Put : HttpMethod.Delete, target);
        request.Headers.Add("Idempotency-Key", operation.IdempotencyKey);
        if (create)
            request.Headers.Add("If-None-Match", "*");
        else
            request.Headers.Add("If-Match", new System.Net.Http.Headers.EntityTagHeaderValue("\"" + Require(operation.RemoteRevision) + "\"").ToString());
        using var response = await transport.SendAsync(request, token).ConfigureAwait(false);
        if (response.StatusCode != (create ? HttpStatusCode.Created : HttpStatusCode.NoContent))
            throw new SyncReadException(response.StatusCode);
        if (!create)
            return null;
        var folder = await response.Content.ReadFromJsonAsync<FolderRevision>(token).ConfigureAwait(false);
        return Require(folder?.Revision);
    }

    private static string Require(string? value) =>
        string.IsNullOrWhiteSpace(value) ? throw new InvalidDataException("The operation is missing a required precondition.") : value;

    private sealed record FolderRevision(string Revision);
}
