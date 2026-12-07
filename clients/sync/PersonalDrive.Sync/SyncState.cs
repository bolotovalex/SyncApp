namespace PersonalDrive.Sync;

public sealed record JobIdentity(Guid Id, string ServerId, string Resource, string RemoteRoot, string LocalRoot)
{
    internal DirectoryIdentity? ExpectedLocalIdentity { get; init; }
}

public sealed record JobCheckpoint(long Generation, string? JournalCursor);

public enum SyncOperationKind
{
    Upload,
    Download,
    DeleteRemote,
    DeleteLocal,
    CreateRemoteDirectory,
    CreateLocalDirectory,
    DeleteRemoteDirectory,
    DeleteLocalDirectory,
    KeepBothDownload,
    MoveRemote,
    MoveLocal,
    MoveRemoteDirectory,
    MoveLocalDirectory,
}

public sealed record QueuedOperation(
    Guid Id,
    SyncOperationKind Kind,
    string Path,
    string? RemoteRevision,
    string? LocalFingerprint,
    string? DestinationPath = null,
    string? TreeManifest = null,
    bool NeedsReview = false)
{
    public string IdempotencyKey => Id.ToString("N");
}

public sealed record FileBaseline(string Path, string? LocalFingerprint, string? RemoteRevision);

public sealed class SyncReconciliationRequiredException(string message) : IOException(message);
