using System;
using System.Runtime.InteropServices;
using System.Text.Json.Nodes;

namespace AllCloud.Services;

/// <summary>The AllCloud engine (Go) loaded into this process from allcloud_engine.dll.</summary>
internal static class NativeEngine
{
    private const string Dll = "allcloud_engine.dll";

    [DllImport(Dll, CallingConvention = CallingConvention.Cdecl)] private static extern IntPtr AllCloudStart(byte[] optsUtf8);
    [DllImport(Dll, CallingConvention = CallingConvention.Cdecl)] private static extern void AllCloudStop();
    [DllImport(Dll, CallingConvention = CallingConvention.Cdecl)] private static extern IntPtr AllCloudAuthorizeDrive(byte[] clientId, byte[] clientSecret);
    [DllImport(Dll, CallingConvention = CallingConvention.Cdecl)] private static extern IntPtr AllCloudVersion();
    [DllImport(Dll, CallingConvention = CallingConvention.Cdecl)] private static extern void AllCloudFree(IntPtr p);

    private static byte[] Utf8(string s) => System.Text.Encoding.UTF8.GetBytes(s + "\0");

    private static string Take(IntPtr p)
    {
        try { return Marshal.PtrToStringUTF8(p) ?? ""; }
        finally { AllCloudFree(p); }
    }

    private static JsonNode Result(IntPtr p)
    {
        var node = JsonNode.Parse(Take(p)) ?? throw new InvalidOperationException("The engine returned no result.");
        var err = node["error"]?.GetValue<string>();
        if (!string.IsNullOrEmpty(err)) throw new EngineException(err);
        return node;
    }

    /// <summary>Starts the engine and returns (url, user, password) of its local rc API.</summary>
    public static (string Url, string User, string Pass) Start(string optionsJson)
    {
        var r = Result(AllCloudStart(Utf8(optionsJson)));
        return (r["url"]!.GetValue<string>(), r["user"]!.GetValue<string>(), r["pass"]!.GetValue<string>());
    }

    /// <summary>Unmounts all drives safely (uploads pending data) and stops the engine.</summary>
    public static void Stop() => AllCloudStop();

    /// <summary>Google sign-in in the default browser; blocks until done.</summary>
    public static string AuthorizeDrive(string? clientId, string? clientSecret) =>
        Result(AllCloudAuthorizeDrive(Utf8(clientId ?? ""), Utf8(clientSecret ?? "")))["blob"]!.GetValue<string>();

    public static string Version() => Take(AllCloudVersion());
}
