using System;
using System.Collections.Generic;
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
/// Runs the AllCloud engine inside this process and talks to it through its
/// local rclone remote control API (127.0.0.1 only, HTTP basic authentication
/// with a password generated at every start).
/// </summary>
public sealed class EngineClient : IDisposable
{
    private readonly HttpClient _http = new() { Timeout = TimeSpan.FromMinutes(30) };
    private string? _url;
    private bool _started;

    public string DataDir => UserDataDir;

    public static string UserDataDir =>
        Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "AllCloud");

    /// <summary>Local folders standing in for cloud accounts (automated tests only).</summary>
    public Dictionary<string, string> TestStores { get; } = new();

    public async Task ConnectAsync(CancellationToken ct)
    {
        var opts = JsonSerializer.Serialize(new { dataDir = UserDataDir, testStores = TestStores });
        var (url, user, pass) = await Task.Run(() => NativeEngine.Start(opts), ct);
        _url = url.TrimEnd('/');
        _http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Basic",
            Convert.ToBase64String(Encoding.ASCII.GetBytes($"{user}:{pass}")));
        _started = true;
    }

    public async Task<JsonNode?> CallAsync(string method, object? body = null, CancellationToken ct = default, TimeSpan? timeout = null)
    {
        if (_url == null) throw new InvalidOperationException("The engine is still starting.");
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

    /// <summary>Unmounts every drive safely (uploads pending data) and stops the engine.</summary>
    public async Task StopAsync()
    {
        if (!_started) return;
        _started = false;
        _url = null;
        await Task.Run(NativeEngine.Stop).ConfigureAwait(false);
    }

    public void Dispose() => _http.Dispose();
}

public sealed class EngineException : Exception
{
    public EngineException(string message) : base(message) { }
}
