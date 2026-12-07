namespace PersonalDrive.Sync;

public sealed record DirectoryIdentity(string Volume, string File);

public interface IDirectoryIdentityProvider
{
    IReadOnlyList<DirectoryIdentity> ReadAncestry(string path);
}

public sealed class SyncRootValidator(IDirectoryIdentityProvider identities)
{
    public DirectoryIdentity Validate(JobIdentity job, IEnumerable<JobIdentity> configured)
    {
        var root = Read(job.LocalRoot);
        foreach (var other in configured)
        {
            if (other.Id == job.Id)
                continue;
            var otherRoot = Read(other.LocalRoot);
            if (root.Contains(otherRoot[0]) || otherRoot.Contains(root[0]))
                throw new IOException("The local synchronization roots overlap.");
        }
        return root[0];
    }

    private IReadOnlyList<DirectoryIdentity> Read(string path)
    {
        var ancestry = identities.ReadAncestry(path);
        if (ancestry.Count == 0 || ancestry.Distinct().Count() != ancestry.Count)
            throw new IOException("The identity and ancestry of the synchronization root cannot be established.");
        return ancestry;
    }
}
