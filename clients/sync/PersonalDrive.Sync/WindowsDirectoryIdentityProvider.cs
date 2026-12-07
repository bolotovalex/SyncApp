using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Runtime.Versioning;
using System.Text;
using Microsoft.Win32.SafeHandles;

namespace PersonalDrive.Sync;

[SupportedOSPlatform("windows")]
public sealed class WindowsDirectoryIdentityProvider : IDirectoryIdentityProvider
{
    public IReadOnlyList<DirectoryIdentity> ReadAncestry(string path)
    {
        var logical = new DirectoryInfo(Path.GetFullPath(path));
        using var root = OpenDirectory(logical.FullName);
        for (var parent = logical.Parent; parent is not null; parent = parent.Parent)
        {
            using var checkedParent = OpenDirectory(parent.FullName);
        }

        var canonical = FinalPath(root);
        var separator = canonical.IndexOf('}', StringComparison.Ordinal) + 1;
        if (!canonical.StartsWith(@"\\?\Volume{", StringComparison.OrdinalIgnoreCase) || separator < 4 ||
            separator >= canonical.Length || canonical[separator] != '\\')
            throw new IOException("The synchronization root is not on an identifiable local volume.");

        var volume = canonical[..separator].ToUpperInvariant();
        var result = new List<DirectoryIdentity>();
        var fullVolume = canonical[..(separator + 1)];
        var current = canonical.TrimEnd('\\');
        while (current.Length >= separator)
        {
            using var directory = OpenDirectory(current.Length == separator ? fullVolume : current);
            result.Add(ReadIdentity(directory, volume));
            if (current.Length == separator)
                break;
            current = current[..current.LastIndexOf('\\')];
        }
        if (result.Count == 0 || result[0] != ReadIdentity(root, volume))
            throw new IOException("The synchronization root changed while resolving its ancestry.");
        return result;
    }

    internal static SafeFileHandle OpenDirectory(string path, bool allowDelete = true)
    {
        const uint readAttributes = 0x80;
        const uint openExisting = 3;
        const uint backupSemantics = 0x02000000;
        const uint openReparsePoint = 0x00200000;
        var handle = CreateFile(path, readAttributes, allowDelete ? 7u : 3u, IntPtr.Zero, openExisting,
            backupSemantics | openReparsePoint, IntPtr.Zero);
        if (handle.IsInvalid || !GetAttributeTag(handle, 9, out var attributes, 8))
        {
            var error = NativeError("Cannot open the local synchronization directory.");
            handle.Dispose();
            throw error;
        }
        if (((FileAttributes)attributes.Attributes & (FileAttributes.Directory | FileAttributes.ReparsePoint)) != FileAttributes.Directory)
        {
            handle.Dispose();
            throw new IOException("Synchronization roots must use directories without reparse points.");
        }
        return handle;
    }

    internal static FileAttributes ReadAttributes(SafeFileHandle handle)
    {
        if (!GetAttributeTag(handle, 9, out var attributes, 8))
            throw NativeError("Cannot check the Windows filesystem object.");
        return (FileAttributes)attributes.Attributes;
    }

    private static string FinalPath(SafeFileHandle directory)
    {
        const uint volumeGuid = 1;
        var buffer = new StringBuilder(512);
        var length = GetFinalPathNameByHandle(directory, buffer, (uint)buffer.Capacity, volumeGuid);
        if (length >= buffer.Capacity)
        {
            buffer.EnsureCapacity(checked((int)length + 1));
            length = GetFinalPathNameByHandle(directory, buffer, (uint)buffer.Capacity, volumeGuid);
        }
        if (length == 0 || length >= buffer.Capacity)
            throw NativeError("Cannot resolve the local synchronization directory.");
        return buffer.ToString();
    }

    private static DirectoryIdentity ReadIdentity(SafeFileHandle directory, string volume)
    {
        if (!GetFileId(directory, 18, out var data, 24) || (data.Low == 0 && data.High == 0))
            throw NativeError("Cannot identify the local synchronization directory.");
        return new(volume, FormattableString.Invariant($"{data.Low:x16}{data.High:x16}"));
    }

    private static IOException NativeError(string message) => new(message, new Win32Exception(Marshal.GetLastPInvokeError()));

    [StructLayout(LayoutKind.Sequential)]
    private struct AttributeTag
    {
        public uint Attributes;
        public uint Tag;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct FileId
    {
        public ulong Serial;
        public ulong Low;
        public ulong High;
    }

    [DllImport("kernel32.dll", EntryPoint = "CreateFileW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    internal static extern SafeFileHandle CreateFile(string name, uint access, uint share, IntPtr security, uint disposition,
        uint flags, IntPtr template);

    [DllImport("kernel32.dll", EntryPoint = "GetFinalPathNameByHandleW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern uint GetFinalPathNameByHandle(SafeFileHandle handle, StringBuilder path, uint length, uint flags);

    [DllImport("kernel32.dll", EntryPoint = "GetFileInformationByHandleEx", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetAttributeTag(SafeFileHandle handle, int informationClass, out AttributeTag information, uint length);

    [DllImport("kernel32.dll", EntryPoint = "GetFileInformationByHandleEx", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetFileId(SafeFileHandle handle, int informationClass, out FileId information, uint length);
}
