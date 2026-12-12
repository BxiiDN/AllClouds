using System;
using System.Diagnostics;
using System.IO;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Threading;
using System.Threading.Tasks;
using AllCloud.Models;

namespace AllCloud.Services;

/// <summary>
/// Talks to the AllCloud engine through its local rclone remote control API
/// (127.0.0.1 only, HTTP basic authentication with a per-start password).
/// </summary>
public sealed class EngineClient : IDisposable
{
    private readonly HttpClient _http = new() { Timeout = TimeSpan.FromMinutes(30) };
    private string? _url;
    private Process? _portable;

    public bool ServiceMode { get; private set; }
    public string DataDir { get; private set; } = "";
    public string EnginePath => Path.Combine(AppContext.BaseDirectory, "allcloud-engine.exe");

    public static string ServiceDataDir =>
        Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData), "AllCloud");

    public static string UserDataDir =>
        Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "AllCloud");

    /// <summary>Connects to the service, or starts the engine in portable mode.</summary>
    public async Task ConnectAsync(CancellationToken ct)
    {
        if (await TryUseInfoAsync(ServiceDataDir, ct)) { ServiceMode = true; DataDir = ServiceDataDir; return; }
        if (await TryUseInfoAsync(UserDataDir, ct)) { ServiceMode = false; DataDir = UserDataDir; return; }
        if (IsServiceInstalled())
        {
            // service installed but not answering yet (e.g. still starting)
            for (int i = 0; i < 60 && !ct.IsCancellationRequested; i++)
            {
                await Task.Delay(1000, ct);
                if (await TryUseInfoAsync(ServiceDataDir, ct)) { ServiceMode = true; DataDir = ServiceDataDir; return; }
            }
            throw new InvalidOperationException("The AllCloud Engine service is not responding. Open Services and start \"AllCloud Engine\", or reinstall AllCloud.");
        }
        // portable mode: run the engine as a child process of the app
        if (!File.Exists(EnginePath)) throw new FileNotFoundException("allcloud-engine.exe is missing next to AllCloud.exe");
        var stale = Path.Combine(UserDataDir, "ui", "rc.json");
        if (File.Exists(stale)) File.Delete(stale);
        var psi = new ProcessStartInfo(EnginePath, $"run --data \"{UserDataDir}\"")
        {
            CreateNoWindow = true,
            UseShellExecute = false,
        };
        _portable = Process.Start(psi);
        for (int i = 0; i < 120 && !ct.IsCancellationRequested; i++)
        {
            await Task.Delay(500, ct);
            if (await TryUseInfoAsync(UserDataDir, ct)) { ServiceMode = false; DataDir = UserDataDir; return; }
            if (_portable is { HasExited: true }) throw new InvalidOperationException($"The engine stopped (exit code {_portable.ExitCode}). See {Path.Combine(UserDataDir, "logs")}.");
        }
        throw new TimeoutException("The engine did not start.");
    }

    private static bool IsServiceInstalled()
    {
        try
        {
            using var key = Microsoft.Win32.Registry.LocalMachine.OpenSubKey(@"SYSTEM\CurrentControlSet\Services\AllCloudEngine");
            return key != null;
        }
        catch { return false; }
    }

    private async Task<bool> TryUseInfoAsync(string dataDir, CancellationToken ct)
    {
        try
        {
            var file = Path.Combine(dataDir, "ui", "rc.json");
            if (!File.Exists(file)) return false;
            var info = JsonNode.Parse(await File.ReadAllTextAsync(file, ct))!;
            var url = info["url"]!.GetValue<string>().TrimEnd('/');
            var user = info["user"]!.GetValue<string>();
            var pass = info["pass"]!.GetValue<string>();
            if (!url.StartsWith("http://127.0.0.1:", StringComparison.Ordinal)) return false;
            _url = url;
            _http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Basic",
                Convert.ToBase64String(Encoding.ASCII.GetBytes($"{user}:{pass}")));
            await CallAsync("allcloud/status", null, ct, TimeSpan.FromSeconds(5));
            return true;
        }
        catch
        {
            _url = null;
            return false;
        }
    }

    public async Task<JsonNode?> CallAsync(string method, object? body = null, CancellationToken ct = default, TimeSpan? timeout = null)
    {
        if (_url == null) throw new InvalidOperationException("Not connected to the engine.");
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        if (timeout is { } t) cts.CancelAfter(t);
        var json = JsonSerializer.Serialize(body ?? new { });
        using var req = new HttpRequestMessage(HttpMethod.Post, $"{_url}/{method}")
        {
            Content = new StringContent(json, Encoding.UTF8, "application/json")
        };
        using var resp = await _http.SendAsync(req, cts.Token);
        var text = await resp.Content.ReadAsStringAsync(cts.Token);
        if (!resp.IsSuccessStatusCode)
        {
            string msg = text;
            try { msg = JsonNode.Parse(text)?["error"]?.GetValue<string>() ?? text; } catch { }
            throw new EngineException(msg);
        }
        return string.IsNullOrWhiteSpace(text) ? null : JsonNode.Parse(text);
    }

    public async Task<EngineStatus> StatusAsync(CancellationToken ct = default)
    {
        var node = await CallAsync("allcloud/status", null, ct, TimeSpan.FromSeconds(20));
        var st = node.Deserialize<EngineStatus>() ?? new EngineStatus();
        // the engine may send null for empty lists
        st.Accounts ??= new();
        st.Drives ??= new();
        st.Settings ??= new();
        st.Tuning ??= new();
        foreach (var d in st.Drives) d.Accounts ??= new();
        return st;
    }

    /// <summary>Stops a portable engine (safe unmount). The service keeps running.</summary>
    public async Task StopPortableAsync()
    {
        if (_portable == null || _portable.HasExited) return;
        try { await CallAsync("allcloud/shutdown", null, default, TimeSpan.FromSeconds(10)); } catch { }
        await Task.Run(() => _portable.WaitForExit(600_000));
    }

    public void Dispose() => _http.Dispose();
}

public sealed class EngineException : Exception
{
    public EngineException(string message) : base(message) { }
}
