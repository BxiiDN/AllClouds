using System;
using System.Collections.Generic;
using System.IO;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;

namespace AllCloud.Services;

public sealed class CustomGame
{
    public string Name { get; set; } = "";
    public string Exe { get; set; } = "";
    public string Arguments { get; set; } = "";
}

/// <summary>Per-user app preferences (small JSON file, no file data).</summary>
public sealed class AppSettings
{
    public string Theme { get; set; } = "System";
    public bool StartWithWindows { get; set; } = true;
    public bool StartMinimized { get; set; } = true;
    public bool CloseToTray { get; set; } = true;
    public bool AutoUpdate { get; set; } = true;
    public DateTime LastUpdateCheck { get; set; }
    public string? GoogleClientId { get; set; }
    /// <summary>Google client secret, DPAPI-encrypted for the current user.</summary>
    public string? GoogleClientSecretProtected { get; set; }
    public List<CustomGame> CustomGames { get; set; } = new();

    [JsonIgnore]
    public string? GoogleClientSecret
    {
        get
        {
            if (string.IsNullOrEmpty(GoogleClientSecretProtected)) return null;
            try
            {
                var raw = ProtectedData.Unprotect(Convert.FromBase64String(GoogleClientSecretProtected), Entropy, DataProtectionScope.CurrentUser);
                return Encoding.UTF8.GetString(raw);
            }
            catch { return null; }
        }
        set
        {
            GoogleClientSecretProtected = string.IsNullOrEmpty(value) ? null :
                Convert.ToBase64String(ProtectedData.Protect(Encoding.UTF8.GetBytes(value), Entropy, DataProtectionScope.CurrentUser));
        }
    }

    private static readonly byte[] Entropy = Encoding.UTF8.GetBytes("AllCloud/app/v1");
    private static string FilePath => Path.Combine(EngineClient.UserDataDir, "app.json");

    public static AppSettings Load()
    {
        try
        {
            if (File.Exists(FilePath))
                return JsonSerializer.Deserialize<AppSettings>(File.ReadAllText(FilePath)) ?? new AppSettings();
        }
        catch { }
        return new AppSettings();
    }

    public void Save()
    {
        Directory.CreateDirectory(Path.GetDirectoryName(FilePath)!);
        var tmp = FilePath + ".tmp";
        File.WriteAllText(tmp, JsonSerializer.Serialize(this, new JsonSerializerOptions { WriteIndented = true }));
        File.Move(tmp, FilePath, true);
    }
}
