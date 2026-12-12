using System;
using System.Diagnostics;
using System.IO;
using System.Linq;
using System.Net.Http;
using System.Reflection;
using System.Security.Cryptography;
using System.Text.Json.Nodes;
using System.Threading;
using System.Threading.Tasks;

namespace AllCloud.Services;

public sealed record UpdateInfo(Version Version, string Tag, string SetupUrl, string? ChecksumUrl, string Notes);

/// <summary>Checks GitHub Releases and installs a newer AllCloud-Setup.exe after verifying its SHA-256.</summary>
public static class Updater
{
    public const string Repo = "BxiiDN/AllClouds";

    public static Version Current
    {
        get
        {
            var v = Assembly.GetExecutingAssembly().GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion ?? "0.0.0";
            v = v.Split('+', '-')[0];
            return Version.TryParse(v, out var ver) ? ver : new Version(0, 0, 0);
        }
    }

    public static string CurrentText =>
        Assembly.GetExecutingAssembly().GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion?.Split('+')[0] ?? "dev";

    private static HttpClient NewClient()
    {
        var h = new HttpClient { Timeout = TimeSpan.FromMinutes(20) };
        h.DefaultRequestHeaders.UserAgent.ParseAdd("AllCloud-Updater");
        return h;
    }

    public static async Task<UpdateInfo?> CheckAsync(CancellationToken ct)
    {
        using var http = NewClient();
        var json = JsonNode.Parse(await http.GetStringAsync($"https://api.github.com/repos/{Repo}/releases/latest", ct))!;
        var tag = json["tag_name"]!.GetValue<string>();
        if (!Version.TryParse(tag.TrimStart('v').Split('-')[0], out var v) || v <= Current) return null;
        var assets = json["assets"]!.AsArray();
        string? setup = null, sums = null;
        foreach (var a in assets)
        {
            var name = a!["name"]!.GetValue<string>();
            var url = a["browser_download_url"]!.GetValue<string>();
            if (name.Equals("AllCloud-Setup.exe", StringComparison.OrdinalIgnoreCase)) setup = url;
            if (name.Equals("SHA256SUMS.txt", StringComparison.OrdinalIgnoreCase)) sums = url;
        }
        if (setup == null) return null;
        return new UpdateInfo(v, tag, setup, sums, json["body"]?.GetValue<string>() ?? "");
    }

    /// <summary>Downloads, verifies and launches the installer. Returns when the installer started.</summary>
    public static async Task InstallAsync(UpdateInfo u, IProgress<double>? progress, CancellationToken ct)
    {
        using var http = NewClient();
        if (u.ChecksumUrl == null) throw new InvalidOperationException("The release has no checksum file; update refused.");
        var sums = await http.GetStringAsync(u.ChecksumUrl, ct);
        var expected = sums.Split('\n').Select(l => l.Trim().Split(' ', StringSplitOptions.RemoveEmptyEntries))
            .Where(p => p.Length == 2 && p[1].TrimStart('*').Equals("AllCloud-Setup.exe", StringComparison.OrdinalIgnoreCase))
            .Select(p => p[0].ToLowerInvariant()).FirstOrDefault() ?? throw new InvalidOperationException("Checksum for the installer not found.");
        var file = Path.Combine(Path.GetTempPath(), $"AllCloud-Setup-{u.Tag}.exe");
        using (var resp = await http.GetAsync(u.SetupUrl, HttpCompletionOption.ResponseHeadersRead, ct))
        {
            resp.EnsureSuccessStatusCode();
            var total = resp.Content.Headers.ContentLength ?? 0;
            await using var src = await resp.Content.ReadAsStreamAsync(ct);
            await using var dst = File.Create(file);
            var buf = new byte[1 << 16];
            long done = 0;
            int n;
            while ((n = await src.ReadAsync(buf, ct)) > 0)
            {
                await dst.WriteAsync(buf.AsMemory(0, n), ct);
                done += n;
                if (total > 0) progress?.Report((double)done / total);
            }
        }
        string actual;
        await using (var fs = File.OpenRead(file)) actual = Convert.ToHexString(await SHA256.HashDataAsync(fs, ct)).ToLowerInvariant();
        if (actual != expected)
        {
            File.Delete(file);
            throw new InvalidOperationException("Downloaded installer failed the integrity check; update refused.");
        }
        Process.Start(new ProcessStartInfo(file, "/SILENT /CLOSEAPPLICATIONS /RESTARTAPPLICATIONS") { UseShellExecute = true });
    }
}
