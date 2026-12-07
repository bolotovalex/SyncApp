using System.Net;
using System.Net.WebSockets;
using System.Text.Json;
using System.Threading.Channels;

namespace PersonalDrive.Sync;

public sealed class SyncJobMonitor(SyncJobRunner runner, SyncJournalClient server)
{
    public async Task WatchAsync(JobIdentity job, SyncDirection direction, JobSchedule schedule, DateTimeOffset enabledAt,
        bool caseSensitivePaths, Func<string, bool> excluded, Action<Exception> onError, CancellationToken cancellationToken)
    {
        if (schedule.Trigger == SyncTrigger.Manual)
            return;

        using var lifetime = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        var signals = Channel.CreateBounded<RunSignal>(new BoundedChannelOptions(1)
        {
            FullMode = BoundedChannelFullMode.DropOldest,
            SingleReader = true,
        });
        using var watcher = schedule.Trigger == SyncTrigger.OnChange ? new FileSystemWatcher(job.LocalRoot)
        {
            IncludeSubdirectories = true,
            NotifyFilter = NotifyFilters.FileName | NotifyFilters.DirectoryName | NotifyFilters.LastWrite | NotifyFilters.Size,
        } : null;
        if (watcher is not null)
        {
            watcher.Changed += (_, change) => SignalLocal(change.FullPath);
            watcher.Created += (_, change) => SignalLocal(change.FullPath);
            watcher.Deleted += (_, change) => SignalLocal(change.FullPath);
            watcher.Renamed += (_, change) => { SignalLocal(change.OldFullPath); SignalLocal(change.FullPath); };
            watcher.Error += (_, _) => signals.Writer.TryWrite(RunSignal.LocalChange);
            watcher.EnableRaisingEvents = true;
        }
        var timer = ProduceTicks(signals.Writer, lifetime.Token);
        var events = watcher is null ? Task.CompletedTask : ProduceHints(job.Resource, signals.Writer, onError, lifetime.Token);
        signals.Writer.TryWrite(RunSignal.PeriodicCheck);
        try
        {
            await foreach (var first in signals.Reader.ReadAllAsync(lifetime.Token).ConfigureAwait(false))
            {
                var signal = first;
                if (watcher is not null)
                {
                    await Task.Delay(TimeSpan.FromMilliseconds(350), lifetime.Token).ConfigureAwait(false);
                    while (signals.Reader.TryRead(out var later))
                        signal = later;
                }
                try
                {
                    await runner.TryRunAsync(job, direction, schedule, enabledAt, signal, caseSensitivePaths, excluded,
                        lifetime.Token).ConfigureAwait(false);
                }
                catch (Exception error) when (error is IOException or HttpRequestException or UnauthorizedAccessException)
                {
                    onError(error);
                }
            }
        }
        finally
        {
            await lifetime.CancelAsync().ConfigureAwait(false);
            try { await Task.WhenAll(timer, events).ConfigureAwait(false); }
            catch (OperationCanceledException) when (lifetime.IsCancellationRequested) { }
        }

        void SignalLocal(string fullPath)
        {
            var relative = Path.GetRelativePath(job.LocalRoot, fullPath).Replace(Path.DirectorySeparatorChar, '/');
            if (!LocalSyncScanner.IsReserved(relative) && !excluded(relative))
                signals.Writer.TryWrite(RunSignal.LocalChange);
        }
    }

    private static async Task ProduceTicks(ChannelWriter<RunSignal> signals, CancellationToken token)
    {
        using var timer = new PeriodicTimer(TimeSpan.FromMinutes(1));
        while (await timer.WaitForNextTickAsync(token).ConfigureAwait(false))
            signals.TryWrite(RunSignal.PeriodicCheck);
    }

    private async Task ProduceHints(string resource, ChannelWriter<RunSignal> signals, Action<Exception> onError, CancellationToken token)
    {
        var delay = 1;
        while (!token.IsCancellationRequested)
        {
            try
            {
                using var socket = await server.ConnectEventsAsync(resource, token).ConfigureAwait(false);
                while (await ReadHintAsync(socket, token).ConfigureAwait(false))
                {
                    signals.TryWrite(RunSignal.ServerHint);
                    delay = 1;
                }
            }
            catch (SyncReadException error) when (error.StatusCode is HttpStatusCode.Unauthorized or HttpStatusCode.Forbidden)
            {
                onError(error);
                return;
            }
            catch (Exception error) when (error is WebSocketException or HttpRequestException or IOException or JsonException)
            {
                onError(error);
            }
            await Task.Delay(TimeSpan.FromSeconds(delay), token).ConfigureAwait(false);
            delay = Math.Min(delay * 2, 60);
        }
    }

    internal static async Task<bool> ReadHintAsync(WebSocket socket, CancellationToken token)
    {
        var buffer = new byte[256];
        var length = 0;
        while (length < buffer.Length)
        {
            var message = await socket.ReceiveAsync(buffer.AsMemory(length), token).ConfigureAwait(false);
            if (message.MessageType == WebSocketMessageType.Close)
                return false;
            if (message.MessageType != WebSocketMessageType.Text)
                throw new InvalidDataException("A synchronization hint must be a text message.");
            length += message.Count;
            if (message.EndOfMessage)
            {
                using var json = JsonDocument.Parse(buffer.AsMemory(0, length));
                if (json.RootElement.ValueKind != JsonValueKind.Object ||
                    !json.RootElement.TryGetProperty("type", out var type) || type.ValueKind != JsonValueKind.String ||
                    type.GetString() != "journal_changed")
                    throw new InvalidDataException("Unexpected synchronization hint.");
                return true;
            }
        }
        throw new InvalidDataException("A synchronization hint exceeded the frame size limit.");
    }
}
