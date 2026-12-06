using System.IO.Pipes;
using System.Security.Principal;

if (args.Length != 1)
{
    Console.Error.WriteLine("Expected a local pipe name.");
    return 2;
}

using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(5));
await using var pipe = new NamedPipeClientStream(
    ".", args[0], PipeDirection.InOut,
    PipeOptions.Asynchronous | PipeOptions.CurrentUserOnly,
    TokenImpersonationLevel.Identification);
await pipe.ConnectAsync(timeout.Token);
await pipe.WriteAsync("PING"u8.ToArray(), timeout.Token);

var response = new byte[4];
await pipe.ReadExactlyAsync(response, timeout.Token);
if (!response.AsSpan().SequenceEqual("PONG"u8))
{
    Console.Error.WriteLine("Unexpected pipe response.");
    return 1;
}

Console.WriteLine("PONG");
return 0;
