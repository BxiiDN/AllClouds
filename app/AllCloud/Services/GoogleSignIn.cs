using System.Threading;
using System.Threading.Tasks;

namespace AllCloud.Services;

/// <summary>
/// Google Drive sign-in: rclone's OAuth flow (inside the engine) opens
/// Google's consent page in the default browser and receives the result on
/// 127.0.0.1. AllCloud requests the full drive scope so that the files that
/// are already in the account can be shown under "Cloud Files".
/// </summary>
public static class GoogleSignIn
{
    public static Task<string> AuthorizeAsync(string? clientId, string? clientSecret, CancellationToken ct) =>
        Task.Run(() => NativeEngine.AuthorizeDrive(clientId, clientSecret)).WaitAsync(ct);
}
