# WinUI feasibility probe

This M0 prototype uses a native WinUI 3 window and a Windows folder picker. It tests a single-process lifecycle. Closing the window after selecting a folder hides it. A background task checks whether the selected path is available and reopens the window with the result. The check does not read or modify the folder's contents. Closing the window again exits.

## Run on Windows

Use the WinUI application development workload, Developer Mode, and .NET SDK 10 or later. Run from the repository root.

```powershell
dotnet build prototypes/windows-winui/WinUIProbe.csproj
dotnet run --no-build --project prototypes/windows-winui/WinUIProbe.csproj
```

Choose an empty temporary folder. Close the window using its system close button. Confirm that the window disappears and returns after about two seconds with the completed check. Close the window again to exit. You can also cancel the picker and close the window to exit without running a check.
