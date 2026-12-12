using System;
using System.Collections.Generic;
using System.Linq;
using System.ComponentModel;
using System.Threading;
using System.Threading.Tasks;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Threading;
using AllCloud.Models;
using AllCloud.Pages;
using AllCloud.Services;

namespace AllCloud;

public partial class MainWindow : Window
{
    private readonly Dictionary<string, UserControl> _pages = new();
    private readonly DispatcherTimer _timer = new() { Interval = TimeSpan.FromSeconds(1) };
    private bool _polling;

    public static MainWindow? Instance { get; private set; }
    public static EngineStatus? Last { get; private set; }
    public static event Action<EngineStatus>? StatusUpdated;

    /// <summary>Delivers a status update to every page; one failing page cannot break the others or the app.</summary>
    private static void Publish(EngineStatus s)
    {
        if (StatusUpdated == null) return;
        foreach (Action<EngineStatus> h in StatusUpdated.GetInvocationList())
        {
            try { h(s); }
            catch (Exception ex) { App.Log($"status handler {h.Method.DeclaringType?.Name}: {ex}"); }
        }
    }

    public MainWindow()
    {
        InitializeComponent();
        Instance = this;
        VersionText.Text = "Version " + Updater.CurrentText;
        var area = SystemParameters.WorkArea;
        Width = Math.Min(Width, area.Width * 0.92);
        Height = Math.Min(Height, area.Height * 0.92);
        MinWidth = Math.Min(MinWidth, Width);
        MinHeight = Math.Min(MinHeight, Height);
        Nav.SelectedIndex = 0;
        Loaded += async (_, _) => await ConnectAsync();
        _timer.Tick += async (_, _) => await PollAsync();
    }

    /// <summary>Opens a page by key (dashboard, drives, accounts, games, performance, settings).</summary>
    public void SelectPage(string key)
    {
        foreach (var o in Nav.Items)
            if (o is ListBoxItem i && (string)i.Tag == key) { Nav.SelectedItem = i; return; }
    }

    private async Task ConnectAsync()
    {
        try
        {
            ConnectionText.Text = "Starting engine…";
            await App.Engine.ConnectAsync(CancellationToken.None);
            ConnectionText.Text = App.Engine.ServiceMode ? "Engine: Windows service" : "Engine: portable mode";
            _timer.Start();
            await PollAsync();
            if (Environment.GetCommandLineArgs().Contains("--selftest-pages")) _ = SelfTestPagesAsync();
            _ = CheckUpdatesAsync();
        }
        catch (Exception ex)
        {
            ConnectionText.Text = "Engine not available";
            ShowError(ex.Message);
        }
    }

    private async Task PollAsync()
    {
        if (_polling) return;
        _polling = true;
        try
        {
            var s = await App.Engine.StatusAsync();
            Last = s;
            ConnectionText.Text = App.Engine.ServiceMode ? "Engine: Windows service" : "Engine: portable mode";
            Publish(s);
        }
        catch (Exception ex)
        {
            ConnectionText.Text = "Engine not responding";
            App.Log("poll: " + ex);
        }
        finally { _polling = false; }
    }

    /// <summary>Test hook: visits every page while status updates arrive.</summary>
    private async Task SelfTestPagesAsync()
    {
        for (int round = 0; round < 2; round++)
            foreach (var key in new[] { "drives", "accounts", "games", "performance", "settings", "dashboard" })
            {
                SelectPage(key);
                await Task.Delay(1500);
                App.Log($"selftest: page {key} ok");
            }
        App.Log("selftest: done");
    }

    public static async Task RefreshAsync()
    {
        if (Instance != null) await Instance.PollAsync();
    }

    private async Task CheckUpdatesAsync()
    {
        if (!App.Settings.AutoUpdate || DateTime.UtcNow - App.Settings.LastUpdateCheck < TimeSpan.FromHours(12)) return;
        try
        {
            var u = await Updater.CheckAsync(CancellationToken.None);
            App.Settings.LastUpdateCheck = DateTime.UtcNow;
            App.Settings.Save();
            if (u != null) ShowError($"AllCloud {u.Tag} is available. Open Settings to install it.");
        }
        catch { }
    }

    private void Nav_SelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (Nav.SelectedItem is not ListBoxItem item) return;
        var key = (string)item.Tag;
        try
        {
            if (!_pages.TryGetValue(key, out var page))
            {
                page = key switch
                {
                    "dashboard" => new DashboardPage(),
                    "drives" => new DrivesPage(),
                    "accounts" => new AccountsPage(),
                    "games" => new GamesPage(),
                    "performance" => new PerformancePage(),
                    _ => new SettingsPage(),
                };
                _pages[key] = page;
            }
            Host.Content = page;
            Scroller.ScrollToTop();
            if (Last != null) Publish(Last);
        }
        catch (Exception ex)
        {
            App.Log($"opening page {key}: {ex}");
            ShowError($"The {item.Content} page could not be opened: {ex.Message}");
        }
    }

    public static void ShowError(string message)
    {
        if (Instance == null) { MessageBox.Show(message, "AllCloud"); return; }
        Instance.ErrorText.Text = message;
        Instance.ErrorBar.Visibility = Visibility.Visible;
    }

    private void DismissError_Click(object sender, RoutedEventArgs e) => ErrorBar.Visibility = Visibility.Collapsed;

    /// <summary>Runs an engine action and reports failures in the error bar.</summary>
    public static async Task<bool> RunAsync(Func<Task> action)
    {
        try
        {
            await action();
            await RefreshAsync();
            return true;
        }
        catch (Exception ex)
        {
            ShowError(ex.Message);
            return false;
        }
    }

    public static async Task MountAllAsync(bool mount)
    {
        if (Last == null) return;
        foreach (var d in Last.Drives)
        {
            if (mount && !d.IsMounted)
                await RunAsync(() => App.Engine.CallAsync("allcloud/drive/mount", new { id = d.Id }));
            else if (!mount && d.IsMounted)
                await RunAsync(() => App.Engine.CallAsync("allcloud/drive/unmount", new { id = d.Id }));
        }
    }

    protected override void OnClosing(CancelEventArgs e)
    {
        if (!App.Exiting && App.Settings.CloseToTray)
        {
            e.Cancel = true;
            Hide();
            return;
        }
        base.OnClosing(e);
    }

    protected override void OnClosed(EventArgs e)
    {
        _timer.Stop();
        base.OnClosed(e);
        if (!App.Exiting) _ = ((App)Application.Current).ExitAsync();
    }
}
