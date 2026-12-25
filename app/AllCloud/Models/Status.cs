using System;
using System.Collections.Generic;
using System.Text.Json.Serialization;

namespace AllCloud.Models;

public sealed class Tuning
{
    [JsonPropertyName("mode")] public string Mode { get; set; } = "balanced";
    [JsonPropertyName("readCacheBytes")] public long ReadCacheBytes { get; set; }
    [JsonPropertyName("dirtyBytes")] public long DirtyBytes { get; set; }
    [JsonPropertyName("readAheadMin")] public long ReadAheadMin { get; set; }
    [JsonPropertyName("readAheadMax")] public long ReadAheadMax { get; set; }
    [JsonPropertyName("downloaders")] public int Downloaders { get; set; }
    [JsonPropertyName("uploaders")] public int Uploaders { get; set; }
    [JsonPropertyName("writeBackDelay")] public long WriteBackDelay { get; set; }
    [JsonPropertyName("packThreshold")] public long PackThreshold { get; set; }
    [JsonPropertyName("packTarget")] public long PackTarget { get; set; }
    [JsonPropertyName("predictiveTrace")] public bool PredictiveTrace { get; set; }
}

public sealed class EngineSettings
{
    [JsonPropertyName("mode")] public string Mode { get; set; } = "balanced";
    [JsonPropertyName("tuning")] public Tuning? Tuning { get; set; }
    [JsonPropertyName("downloadLimitKBps")] public long DownloadLimitKBps { get; set; }
    [JsonPropertyName("uploadLimitKBps")] public long UploadLimitKBps { get; set; }
}

public sealed class DriveStats
{
    [JsonPropertyName("bytesRead")] public long BytesRead { get; set; }
    [JsonPropertyName("bytesWritten")] public long BytesWritten { get; set; }
    [JsonPropertyName("bytesDownloaded")] public long BytesDownloaded { get; set; }
    [JsonPropertyName("bytesUploaded")] public long BytesUploaded { get; set; }
    [JsonPropertyName("bytesPrefetched")] public long BytesPrefetched { get; set; }
    [JsonPropertyName("requests")] public long Requests { get; set; }
    [JsonPropertyName("errors")] public long Errors { get; set; }
    [JsonPropertyName("checksumErrors")] public long ChecksumErrors { get; set; }
    [JsonPropertyName("dedupBytes")] public long DedupBytes { get; set; }
    [JsonPropertyName("pendingUploads")] public long PendingUploads { get; set; }
    [JsonPropertyName("cacheBytes")] public long CacheBytes { get; set; }
    [JsonPropertyName("cacheHits")] public long CacheHits { get; set; }
    [JsonPropertyName("cacheMisses")] public long CacheMisses { get; set; }
    [JsonPropertyName("dirtyBytes")] public long DirtyBytes { get; set; }
    [JsonPropertyName("files")] public long Files { get; set; }
    [JsonPropertyName("storedBytes")] public long StoredBytes { get; set; }
    [JsonPropertyName("logicalBytes")] public long LogicalBytes { get; set; }
    [JsonPropertyName("uploadProblem")] public string? UploadProblem { get; set; }
}

public sealed class AccountStatus
{
    [JsonPropertyName("id")] public string Id { get; set; } = "";
    [JsonPropertyName("provider")] public string Provider { get; set; } = "";
    [JsonPropertyName("label")] public string Label { get; set; } = "";
    [JsonPropertyName("status")] public string Status { get; set; } = "";
    [JsonPropertyName("error")] public string? Error { get; set; }
    [JsonPropertyName("total")] public long Total { get; set; }
    [JsonPropertyName("used")] public long Used { get; set; }
    [JsonPropertyName("free")] public long Free { get; set; }
    [JsonPropertyName("latencyMs")] public double LatencyMs { get; set; }
    [JsonPropertyName("existingFiles")] public bool ExistingFiles { get; set; } = true;

    public string FilesHint => ExistingFiles ? "" :
        "Existing Google Drive files are not shown yet: AllCloud was signed in with limited access. Click Sign in again to show them in Cloud Files.";

    public string ProviderName => Provider switch { "drive" => "Google Drive", "terabox" => "TeraBox", _ => Provider };
    public string UsageText => Total > 0 ? $"{Format.Bytes(Used)} of {Format.Bytes(Total)}" : "Capacity unknown";
    public double UsagePercent => Total > 0 ? 100.0 * Used / Total : 0;
    public string LatencyText => LatencyMs > 0 ? $"{LatencyMs:0} ms" : "–";
    public string StatusText => Status switch { "online" => "Connected", "offline" => "Offline – retrying", "error" => "Sign-in problem", "connecting" => "Connecting", _ => Status };
}

public sealed class DriveStatus
{
    [JsonPropertyName("id")] public string Id { get; set; } = "";
    [JsonPropertyName("name")] public string Name { get; set; } = "";
    [JsonPropertyName("letter")] public string Letter { get; set; } = "";
    [JsonPropertyName("accounts")] public List<string> Accounts { get; set; } = new();
    [JsonPropertyName("blockSize")] public long BlockSize { get; set; }
    [JsonPropertyName("autoMount")] public bool AutoMount { get; set; }
    [JsonPropertyName("status")] public string Status { get; set; } = "";
    [JsonPropertyName("error")] public string? Error { get; set; }
    [JsonPropertyName("total")] public long Total { get; set; }
    [JsonPropertyName("used")] public long Used { get; set; }
    [JsonPropertyName("free")] public long Free { get; set; }
    [JsonPropertyName("stats")] public DriveStats? Stats { get; set; }

    public bool IsMounted => Status == "mounted";
    /// <summary>Error of the drive, or why its cloud account refuses uploads.</summary>
    public string? Problem => !string.IsNullOrEmpty(Error) ? Error
        : string.IsNullOrEmpty(Stats?.UploadProblem) ? null
        : $"The cloud account refuses uploads, so new writes to this drive fail. Use \"Sign in again\" on Cloud accounts. ({Stats!.UploadProblem})";
    public string Title => $"{Name} ({Letter}:)";
    public string UsageText => Total > 0 ? $"{Format.Bytes(Free)} free of {Format.Bytes(Total)}" : "Capacity unknown";
    public double UsagePercent => Total > 0 ? 100.0 * Used / Total : 0;
    public string StatusText => Status switch
    {
        "mounted" => "Mounted",
        "mounting" => "Mounting",
        "unmounted" => "Not mounted",
        "flushing" => "Uploading pending data",
        "error" => "Error",
        _ => Status
    };
    public string Details => $"{Accounts.Count} account(s) · {BlockSize / (1024 * 1024)} MiB blocks" + (AutoMount ? " · mounts at startup" : "");

    /// <summary>Separates AllCloud's own data from other files that already fill the accounts.</summary>
    public string SpaceBreakdown
    {
        get
        {
            if (Total <= 0) return "";
            long mine = Stats?.StoredBytes ?? 0;
            long other = Math.Max(0, Used - mine);
            var s = $"Files on this drive: {Format.Bytes(Stats?.LogicalBytes ?? 0)} (stored in the cloud: {Format.Bytes(mine)})";
            if (other > 0) s += $" · other files already in these accounts: {Format.Bytes(other)}";
            return s;
        }
    }
}

public sealed class EngineStatus
{
    [JsonPropertyName("accounts")] public List<AccountStatus> Accounts { get; set; } = new();
    [JsonPropertyName("drives")] public List<DriveStatus> Drives { get; set; } = new();
    [JsonPropertyName("settings")] public EngineSettings Settings { get; set; } = new();
    [JsonPropertyName("tuning")] public Tuning Tuning { get; set; } = new();
    [JsonPropertyName("version")] public string Version { get; set; } = "";
    [JsonPropertyName("time")] public long Time { get; set; }
}

public static class Format
{
    public static string Bytes(long n)
    {
        if (n < 0) return "–";
        string[] u = { "B", "KB", "MB", "GB", "TB", "PB" };
        double v = n;
        int i = 0;
        while (v >= 1000 && i < u.Length - 1) { v /= 1000; i++; }
        return i == 0 ? $"{n} B" : $"{v:0.#} {u[i]}";
    }

    public static string Speed(double bytesPerSecond) => bytesPerSecond < 1 ? "0 B/s" : Bytes((long)bytesPerSecond) + "/s";
}
