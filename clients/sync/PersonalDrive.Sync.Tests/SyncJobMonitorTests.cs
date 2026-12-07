using System.Net.WebSockets;
using System.Text;
using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class SyncJobMonitorTests
{
    [TestMethod]
    public async Task ServerHintsHandleFragmentsAndClose()
    {
        using var socket = new Socket([
            (WebSocketMessageType.Text, false, "{\"type\":"),
            (WebSocketMessageType.Text, true, "\"journal_changed\"}"),
            (WebSocketMessageType.Close, true, ""),
        ]);
        Assert.IsTrue(await SyncJobMonitor.ReadHintAsync(socket, default));
        Assert.IsFalse(await SyncJobMonitor.ReadHintAsync(socket, default));
    }

    [TestMethod]
    public async Task InvalidAndOversizedMessagesDoNotTriggerSynchronization()
    {
        using var binary = new Socket([(WebSocketMessageType.Binary, true, "")]);
        await Assert.ThrowsExactlyAsync<InvalidDataException>(() => SyncJobMonitor.ReadHintAsync(binary, default));
        using var oversized = new Socket([(WebSocketMessageType.Text, false, new string('x', 256))]);
        await Assert.ThrowsExactlyAsync<InvalidDataException>(() => SyncJobMonitor.ReadHintAsync(oversized, default));
    }

    private sealed class Socket(IEnumerable<(WebSocketMessageType Type, bool End, string Payload)> fragments) : WebSocket
    {
        private readonly Queue<(WebSocketMessageType Type, bool End, string Payload)> queue = new(fragments);
        public override WebSocketCloseStatus? CloseStatus => null;
        public override string? CloseStatusDescription => null;
        public override WebSocketState State => WebSocketState.Open;
        public override string? SubProtocol => null;
        public override void Abort() { }
        public override void Dispose() { }
        public override Task CloseAsync(WebSocketCloseStatus closeStatus, string? statusDescription, CancellationToken cancellationToken) =>
            Task.CompletedTask;
        public override Task CloseOutputAsync(WebSocketCloseStatus closeStatus, string? statusDescription, CancellationToken cancellationToken) =>
            Task.CompletedTask;
        public override Task SendAsync(ArraySegment<byte> buffer, WebSocketMessageType messageType, bool endOfMessage,
            CancellationToken cancellationToken) => throw new NotSupportedException();
        public override Task<WebSocketReceiveResult> ReceiveAsync(ArraySegment<byte> buffer, CancellationToken cancellationToken)
        {
            var frame = queue.Dequeue();
            var count = Encoding.UTF8.GetBytes(frame.Payload, buffer.AsSpan());
            return Task.FromResult(new WebSocketReceiveResult(count, frame.Type, frame.End));
        }
    }
}
