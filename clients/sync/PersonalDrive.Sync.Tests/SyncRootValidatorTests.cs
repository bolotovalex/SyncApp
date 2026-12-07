using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncRootValidatorTests
{
    [TestMethod]
    public void WindowsRootIdentitiesRejectOverlapAndReplacementAfterReopen()
    {
        if (!OperatingSystem.IsWindows())
        {
            Assert.Inconclusive("Windows directory identity is platform-specific.");
            return;
        }
        var fixture = Directory.CreateTempSubdirectory("personal-drive-roots-");
        try
        {
            var database = Path.Combine(fixture.FullName, "state.sqlite");
            var state = new SqliteSyncState(database);
            var validator = new SyncRootValidator(new WindowsDirectoryIdentityProvider());
            var root = fixture.CreateSubdirectory("Selected");
            var child = root.CreateSubdirectory("nested");
            var sibling = fixture.CreateSubdirectory("sibling");
            var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", root.FullName);
            state.RegisterValidatedJob(job, validator);
            Assert.ThrowsExactly<IOException>(() => state.RegisterValidatedJob(
                job with { Id = Guid.NewGuid(), LocalRoot = child.FullName }, validator));
            Assert.ThrowsExactly<IOException>(() => state.RegisterValidatedJob(
                job with { Id = Guid.NewGuid(), LocalRoot = fixture.FullName }, validator));
            Assert.ThrowsExactly<IOException>(() => state.RegisterValidatedJob(
                job with { Id = Guid.NewGuid(), LocalRoot = root.FullName.ToUpperInvariant() }, validator));
            state.RegisterValidatedJob(job with { Id = Guid.NewGuid(), LocalRoot = sibling.FullName }, validator);

            var renamed = Path.Combine(fixture.FullName, "original-root");
            Directory.Move(root.FullName, renamed);
            fixture.CreateSubdirectory("Selected");
            state = new SqliteSyncState(database);
            Assert.ThrowsExactly<InvalidOperationException>(() => state.RegisterValidatedJob(job, validator));
        }
        finally { fixture.Delete(recursive: true); }
    }

    [TestMethod]
    public void AliasesWithDifferentSpellingCannotBypassAncestry()
    {
        var validator = new SyncRootValidator(new Aliases());
        var job = new JobIdentity(Guid.NewGuid(), "server", "team", "", "first-alias");
        var other = job with { Id = Guid.NewGuid(), LocalRoot = "another-alias" };
        Assert.ThrowsExactly<IOException>(() => validator.Validate(job, [other]));
    }

    private sealed class Aliases : IDirectoryIdentityProvider
    {
        public IReadOnlyList<DirectoryIdentity> ReadAncestry(string path) => path == "first-alias"
            ? [new("volume", "folder"), new("volume", "root")]
            : [new("volume", "child"), new("volume", "folder"), new("volume", "root")];
    }
}
