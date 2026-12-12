using System;
using System.Diagnostics;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace AllCloud.Services;

/// <summary>
/// Google Drive sign-in. Runs rclone's OAuth flow (inside allcloud-engine
/// authorize) in the signed-in user's session: the default browser opens on
/// Google's own consent page, the result comes back to 127.0.0.1 and is
/// handed to the engine, which stores it encrypted. AllCloud only requests
/// the drive.file scope: it can only see files it created itself.
/// </summary>
public static class GoogleSignIn
{
    public static async Task<string> AuthorizeAsync(string enginePath, string? clientId, string? clientSecret, CancellationToken ct)
    {
        var args = "authorize drive";
        if (!string.IsNullOrWhiteSpace(clientId) && !string.IsNullOrWhiteSpace(clientSecret))
            args += $" \"{clientId}\" \"{clientSecret}\"";
        var psi = new ProcessStartInfo(enginePath, args)
        {
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
        };
        using var p = Process.Start(psi) ?? throw new InvalidOperationException("Could not start the sign-in helper.");
        using var reg = ct.Register(() => { try { p.Kill(true); } catch { } });
        var outTask = p.StandardOutput.ReadToEndAsync(ct);
        var errTask = p.StandardError.ReadToEndAsync(ct);
        await p.WaitForExitAsync(ct);
        var output = await outTask;
        var err = await errTask;
        const string start = "Paste the following into your remote machine --->";
        const string end = "<---End paste";
        int a = output.IndexOf(start, StringComparison.Ordinal);
        int b = output.IndexOf(end, StringComparison.Ordinal);
        if (p.ExitCode != 0 || a < 0 || b < a)
            throw new InvalidOperationException("Google sign-in did not complete. " + LastLine(err));
        return output.Substring(a + start.Length, b - a - start.Length).Trim();
    }

    private static string LastLine(string s)
    {
        var lines = s.Trim().Split('\n');
        var sb = new StringBuilder();
        for (int i = Math.Max(0, lines.Length - 2); i < lines.Length; i++) sb.Append(lines[i].Trim()).Append(' ');
        return sb.ToString().Trim();
    }
}
