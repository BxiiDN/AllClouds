using System;
using System.Diagnostics;
using System.IO;
using System.Linq;
using System.Windows;
using System.Windows.Controls;
using AllCloud.Models;
using AllCloud.Services;
using Microsoft.Win32;

namespace AllCloud.Pages;

public partial class GamesPage : UserControl
{
    private string _drivesKey = "";

    public GamesPage()
    {
        InitializeComponent();
        LauncherList.ItemsSource = GameScanner.Launchers();
        MainWindow.StatusUpdated += OnStatus;
        Loaded += (_, _) => Scan();
    }

    private void OnStatus(EngineStatus s)
    {
        var mounted = s.Drives.Where(d => d.IsMounted).ToList();
        var key = string.Join(",", mounted.Select(d => d.Id));
        if (key == _drivesKey) return;
        _drivesKey = key;
        var selected = (DriveBox.SelectedItem as DriveStatus)?.Id;
        DriveBox.ItemsSource = mounted;
        DriveBox.SelectedItem = mounted.FirstOrDefault(d => d.Id == selected) ?? mounted.FirstOrDefault();
        Scan();
    }

    private DriveStatus? SelectedDrive => DriveBox.SelectedItem as DriveStatus;

    private bool _scanning;

    /// <summary>Scans launchers off the UI thread (it touches the cloud drive and the registry).</summary>
    private async void Scan()
    {
        if (_scanning) return;
        _scanning = true;
        try
        {
            var letters = MainWindow.Last?.Drives.Where(d => d.IsMounted).Select(d => d.Letter).ToList() ?? new();
            var custom = App.Settings.CustomGames.ToList();
            var games = await System.Threading.Tasks.Task.Run(() => GameScanner.Games(letters, custom));
            GameList.ItemsSource = games;
            NoGames.Visibility = games.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        }
        catch (Exception ex)
        {
            App.Log("game scan: " + ex);
            MainWindow.ShowError("Scanning games failed: " + ex.Message);
        }
        finally { _scanning = false; }
    }

    private void DriveBox_SelectionChanged(object sender, SelectionChangedEventArgs e) { }
    private void Refresh_Click(object sender, RoutedEventArgs e) => Scan();

    private static GameEntry? G(object sender) => (sender as Button)?.Tag as GameEntry;

    private static void Open(string target)
    {
        try { Process.Start(new ProcessStartInfo(target) { UseShellExecute = true }); }
        catch (Exception ex) { MainWindow.ShowError(ex.Message); }
    }

    private void Play_Click(object sender, RoutedEventArgs e)
    {
        if (G(sender) is not { } g) return;
        if (g.PlayUri != null) Open(g.PlayUri);
        else if (g.Exe != null)
        {
            try { Process.Start(new ProcessStartInfo(g.Exe) { WorkingDirectory = Path.GetDirectoryName(g.Exe)!, UseShellExecute = true }); }
            catch (Exception ex) { MainWindow.ShowError(ex.Message); }
        }
    }

    private void Verify_Click(object sender, RoutedEventArgs e)
    {
        if (G(sender) is not { } g) return;
        if (g.VerifyUri != null) Open(g.VerifyUri);
        else MainWindow.ShowError($"Use the verify/repair function of {g.Launcher} for this game.");
    }

    private void Folder_Click(object sender, RoutedEventArgs e)
    {
        if (G(sender) is { } g && Directory.Exists(g.InstallDir)) Open(g.InstallDir);
    }

    private async void Warm_Click(object sender, RoutedEventArgs e)
    {
        if (G(sender) is not { } g) return;
        var drive = MainWindow.Last?.Drives.FirstOrDefault(d => d.IsMounted && string.Equals(d.Letter, g.DriveLetter, StringComparison.OrdinalIgnoreCase));
        if (drive == null) return;
        var path = "/" + g.InstallDir.Substring(3).Replace('\\', '/');
        var b = (Button)sender;
        b.IsEnabled = false;
        try
        {
            var r = await App.Engine.CallAsync("allcloud/drive/prefetch", new { id = drive.Id, path });
            var n = r?["bytes"]?.GetValue<long>() ?? 0;
            MainWindow.ShowError($"{g.Name}: {Format.Bytes(n)} loaded into RAM. Start the game now.");
        }
        catch (EngineException ex) when (ex.Message.Contains("no such file"))
        {
            MainWindow.ShowError($"{g.Name} has no recorded start-up yet. Play it once; AllCloud learns which files it needs.");
        }
        catch (Exception ex) { MainWindow.ShowError(ex.Message); }
        finally { b.IsEnabled = true; }
    }

    private void AddExe_Click(object sender, RoutedEventArgs e)
    {
        var dlg = new OpenFileDialog { Filter = "Programs (*.exe)|*.exe", Title = "Choose the game's executable on an AllCloud drive" };
        if (dlg.ShowDialog(Window.GetWindow(this)) != true) return;
        var letters = MainWindow.Last?.Drives.Select(d => d.Letter).ToList() ?? new();
        if (!letters.Any(l => dlg.FileName.StartsWith(l + ":", StringComparison.OrdinalIgnoreCase)))
        {
            MainWindow.ShowError("Choose a program stored on an AllCloud drive.");
            return;
        }
        App.Settings.CustomGames.Add(new CustomGame { Name = Path.GetFileNameWithoutExtension(dlg.FileName), Exe = dlg.FileName });
        App.Settings.Save();
        Scan();
    }

    private void OpenLauncher_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not Launcher l) return;
        if (!l.Installed) { MainWindow.ShowError($"{l.Name} is not installed on this PC."); return; }
        Open(l.OpenUri ?? l.Path!);
    }

    private void Prepare_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not Launcher l) return;
        if (l.Key == "xbox") { MainWindow.ShowError(l.Support); return; }
        if (SelectedDrive is not { } d) { MainWindow.ShowError("Mount an AllCloud drive first."); return; }
        try
        {
            if (l.Key == "steam")
            {
                var lib = GameScanner.AddSteamLibrary(d.Letter);
                MainWindow.ShowError($"{lib} was added to Steam. Start Steam and pick this library when installing a game.");
                return;
            }
            var dir = $"{d.Letter}:\\{l.FolderName}";
            Directory.CreateDirectory(dir);
            Clipboard.SetText(dir);
            MainWindow.ShowError($"Created {dir} and copied the path. Paste it as install location in {l.Name}.");
        }
        catch (Exception ex) { MainWindow.ShowError(ex.Message); }
    }
}
