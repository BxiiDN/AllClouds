using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.IO;
using System.Linq;
using System.Text.Json.Nodes;
using Microsoft.Win32;

namespace AllCloud.Services;

public sealed class Launcher
{
    public string Name { get; init; } = "";
    public string Key { get; init; } = "";
    public bool Installed { get; init; }
    public string? Path { get; init; }
    public string Support { get; init; } = "";
    public string? OpenUri { get; init; }
    public string FolderName { get; init; } = "";
}

public sealed class GameEntry
{
    public string Name { get; init; } = "";
    public string Launcher { get; init; } = "";
    public string InstallDir { get; init; } = "";
    public long SizeBytes { get; init; }
    public string? PlayUri { get; init; }
    public string? Exe { get; init; }
    public string? VerifyUri { get; init; }
    public string SizeText => SizeBytes > 0 ? Models.Format.Bytes(SizeBytes) : "";
    public string DriveLetter => InstallDir.Length >= 2 ? InstallDir.Substring(0, 1).ToUpperInvariant() : "";
}

/// <summary>Finds game launchers and games installed on AllCloud drives.</summary>
public static class GameScanner
{
    public static List<Launcher> Launchers()
    {
        var list = new List<Launcher>
        {
            new() { Key = "steam", Name = "Steam", Path = SteamPath(), Installed = SteamPath() != null, OpenUri = "steam://open/main", FolderName = "SteamLibrary",
                    Support = "AllCloud can register the drive as a Steam library (Steam must be closed). Install, update, DLC and Verify integrity run through Steam." },
            new() { Key = "epic", Name = "Epic Games Launcher", Path = AppPath(@"Epic Games\Launcher\Portal\Binaries\Win64\EpicGamesLauncher.exe"), OpenUri = "com.epicgames.launcher://store",
                    Installed = AppPath(@"Epic Games\Launcher\Portal\Binaries\Win64\EpicGamesLauncher.exe") != null, FolderName = @"Games\Epic",
                    Support = "Choose the prepared folder on the AllCloud drive as install location when installing a game." },
            new() { Key = "ea", Name = "EA app", Path = AppPath(@"Electronic Arts\EA Desktop\EA Desktop\EADesktop.exe"), Installed = AppPath(@"Electronic Arts\EA Desktop\EA Desktop\EADesktop.exe") != null,
                    FolderName = @"Games\EA", OpenUri = "origin2://library/open",
                    Support = "Set the install folder in EA app settings > Download. EA's background service needs the drive to be mounted by the AllCloud service (installer version)." },
            new() { Key = "ubisoft", Name = "Ubisoft Connect", Path = AppPath(@"Ubisoft\Ubisoft Game Launcher\UbisoftConnect.exe"), Installed = AppPath(@"Ubisoft\Ubisoft Game Launcher\UbisoftConnect.exe") != null,
                    FolderName = @"Games\Ubisoft", OpenUri = "uplay://",
                    Support = "Set the default installation folder in Ubisoft Connect settings > Downloads." },
            new() { Key = "battlenet", Name = "Battle.net", Path = AppPath(@"Battle.net\Battle.net Launcher.exe"), Installed = AppPath(@"Battle.net\Battle.net Launcher.exe") != null,
                    FolderName = @"Games\Battle.net", OpenUri = "battlenet://",
                    Support = "Choose the prepared folder when installing a game." },
            new() { Key = "rockstar", Name = "Rockstar Games Launcher", Path = AppPath(@"Rockstar Games\Launcher\Launcher.exe"), Installed = AppPath(@"Rockstar Games\Launcher\Launcher.exe") != null,
                    FolderName = @"Games\Rockstar",
                    Support = "Choose the prepared folder as install location." },
            new() { Key = "gog", Name = "GOG GALAXY", Path = AppPath(@"GOG Galaxy\GalaxyClient.exe"), Installed = AppPath(@"GOG Galaxy\GalaxyClient.exe") != null,
                    FolderName = @"Games\GOG", OpenUri = "goggalaxy://openGalaxy",
                    Support = "Set the install location in GOG GALAXY settings > Installing, updating." },
            new() { Key = "xbox", Name = "Xbox app", Installed = false,
                    Support = "Not supported: Xbox/Microsoft Store games require an NTFS volume with features (MSIXVC, Gaming Services filter) that WinFsp drives do not provide." },
        };
        return list;
    }

    private static string? AppPath(string relative)
    {
        foreach (var root in new[] { Environment.GetFolderPath(Environment.SpecialFolder.ProgramFilesX86), Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles) })
        {
            var p = Path.Combine(root, relative);
            if (File.Exists(p)) return p;
        }
        return null;
    }

    public static string? SteamPath()
    {
        try
        {
            using var k = Registry.CurrentUser.OpenSubKey(@"Software\Valve\Steam");
            var p = k?.GetValue("SteamPath") as string;
            if (!string.IsNullOrEmpty(p) && Directory.Exists(p)) return Path.GetFullPath(p);
        }
        catch { }
        return null;
    }

    /// <summary>Games whose install folder is on one of the given drive letters.</summary>
    public static List<GameEntry> Games(IReadOnlyCollection<string> letters, IEnumerable<CustomGame> custom)
    {
        bool OnAllCloud(string? p) => !string.IsNullOrEmpty(p) && p.Length >= 2 && p[1] == ':' &&
                                       letters.Contains(p.Substring(0, 1), StringComparer.OrdinalIgnoreCase);
        var games = new List<GameEntry>();
        // Steam
        var steam = SteamPath();
        if (steam != null)
        {
            foreach (var lib in SteamLibraries(steam).Where(OnAllCloud))
            {
                var apps = Path.Combine(lib, "steamapps");
                if (!Directory.Exists(apps)) continue;
                foreach (var acf in Directory.EnumerateFiles(apps, "appmanifest_*.acf"))
                {
                    try
                    {
                        var st = VdfNode.Parse(File.ReadAllText(acf))["AppState"];
                        if (st == null) continue;
                        var id = st.Str("appid");
                        long.TryParse(st.Str("SizeOnDisk"), out var size);
                        games.Add(new GameEntry
                        {
                            Name = st.Str("name") ?? id ?? "", Launcher = "Steam",
                            InstallDir = Path.Combine(apps, "common", st.Str("installdir") ?? ""), SizeBytes = size,
                            PlayUri = $"steam://rungameid/{id}", VerifyUri = $"steam://validate/{id}"
                        });
                    }
                    catch { }
                }
            }
        }
        // Epic
        var manifests = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData), @"Epic\EpicGamesLauncher\Data\Manifests");
        if (Directory.Exists(manifests))
        {
            foreach (var item in Directory.EnumerateFiles(manifests, "*.item"))
            {
                try
                {
                    var j = JsonNode.Parse(File.ReadAllText(item))!;
                    var loc = j["InstallLocation"]?.GetValue<string>();
                    if (!OnAllCloud(loc)) continue;
                    var app = j["AppName"]?.GetValue<string>() ?? "";
                    games.Add(new GameEntry
                    {
                        Name = j["DisplayName"]?.GetValue<string>() ?? app, Launcher = "Epic Games", InstallDir = loc!,
                        SizeBytes = j["InstallSize"]?.GetValue<long>() ?? 0,
                        PlayUri = $"com.epicgames.launcher://apps/{Uri.EscapeDataString(app)}?action=launch&silent=true"
                    });
                }
                catch { }
            }
        }
        // GOG
        try
        {
            using var gog = Registry.LocalMachine.OpenSubKey(@"SOFTWARE\WOW6432Node\GOG.com\Games");
            if (gog != null)
                foreach (var sub in gog.GetSubKeyNames())
                {
                    using var g = gog.OpenSubKey(sub);
                    var path = g?.GetValue("path") as string;
                    if (!OnAllCloud(path)) continue;
                    games.Add(new GameEntry
                    {
                        Name = g!.GetValue("gameName") as string ?? sub, Launcher = "GOG", InstallDir = path!,
                        Exe = g.GetValue("exe") as string, PlayUri = $"goggalaxy://openGameView/{sub}"
                    });
                }
        }
        catch { }
        // games the user added (EA, Ubisoft, Battle.net, Rockstar, standalone)
        foreach (var c in custom)
        {
            if (!OnAllCloud(c.Exe)) continue;
            games.Add(new GameEntry { Name = c.Name, Launcher = "Standalone", InstallDir = Path.GetDirectoryName(c.Exe) ?? "", Exe = c.Exe });
        }
        return games.OrderBy(g => g.Name, StringComparer.CurrentCultureIgnoreCase).ToList();
    }

    public static List<string> SteamLibraries(string steamPath)
    {
        var libs = new List<string> { steamPath };
        var vdf = Path.Combine(steamPath, "steamapps", "libraryfolders.vdf");
        if (!File.Exists(vdf)) return libs;
        try
        {
            var root = VdfNode.Parse(File.ReadAllText(vdf))["libraryfolders"];
            if (root != null)
                foreach (var kv in root.Children)
                {
                    var p = kv.Value.Str("path") ?? kv.Value.Value;
                    if (!string.IsNullOrEmpty(p) && !libs.Contains(p, StringComparer.OrdinalIgnoreCase)) libs.Add(p);
                }
        }
        catch { }
        return libs;
    }

    public static bool SteamRunning() => Process.GetProcessesByName("steam").Length > 0;

    /// <summary>
    /// Adds X:\SteamLibrary to Steam's library list. Steam must be closed; the
    /// original file is backed up next to it.
    /// </summary>
    public static string AddSteamLibrary(string letter)
    {
        var steam = SteamPath() ?? throw new InvalidOperationException("Steam is not installed.");
        if (SteamRunning()) throw new InvalidOperationException("Close Steam completely (Steam > Exit) and try again.");
        var lib = $"{letter}:\\SteamLibrary";
        Directory.CreateDirectory(Path.Combine(lib, "steamapps"));
        var vdfPath = Path.Combine(steam, "steamapps", "libraryfolders.vdf");
        VdfNode root;
        if (File.Exists(vdfPath))
        {
            root = VdfNode.Parse(File.ReadAllText(vdfPath));
            File.Copy(vdfPath, vdfPath + ".allcloud-backup", true);
        }
        else root = new VdfNode();
        var folders = root["libraryfolders"];
        if (folders == null) { folders = new VdfNode(); root.Children.Add(new("libraryfolders", folders)); }
        foreach (var kv in folders.Children)
            if (string.Equals(kv.Value.Str("path")?.TrimEnd('\\'), lib, StringComparison.OrdinalIgnoreCase)) return lib;
        int next = 0;
        foreach (var kv in folders.Children) if (int.TryParse(kv.Key, out var n) && n >= next) next = n + 1;
        var contentId = ((ulong)Random.Shared.NextInt64(long.MaxValue)).ToString();
        var entry = new VdfNode();
        void Add(string k, string v) => entry.Children.Add(new(k, new VdfNode { Value = v }));
        Add("path", lib);
        Add("label", "AllCloud");
        Add("contentid", contentId);
        Add("totalsize", "0");
        Add("update_clean_bytes_tally", "0");
        Add("time_last_update_verified", "0");
        entry.Children.Add(new("apps", new VdfNode()));
        folders.Children.Add(new(next.ToString(), entry));
        File.WriteAllText(vdfPath, folders.Serialize("libraryfolders"));
        var marker = new VdfNode();
        marker.Children.Add(new("contentid", new VdfNode { Value = contentId }));
        marker.Children.Add(new("label", new VdfNode { Value = "AllCloud" }));
        File.WriteAllText(Path.Combine(lib, "libraryfolder.vdf"), marker.Serialize("libraryfolder"));
        return lib;
    }
}
