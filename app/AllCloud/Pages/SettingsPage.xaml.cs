using System;
using System.Diagnostics;
using System.IO;
using System.Threading;
using System.Windows;
using System.Windows.Controls;
using AllCloud.Services;

namespace AllCloud.Pages;

public partial class SettingsPage : UserControl
{
    private bool _init = true;
    private UpdateInfo? _update;

    public SettingsPage()
    {
        InitializeComponent();
        var s = App.Settings;
        ThemeBox.SelectedIndex = s.Theme switch { "Light" => 1, "Dark" => 2, _ => 0 };
        StartBox.IsChecked = s.StartWithWindows;
        MinBox.IsChecked = s.StartMinimized;
        TrayBox.IsChecked = s.CloseToTray;
        UpdateBox.IsChecked = s.AutoUpdate;
        ClientIdBox.Text = s.GoogleClientId ?? "";
        MainWindow.StatusUpdated += st =>
            AboutText.Text = $"AllCloud {Updater.CurrentText} · engine {st.Version} · " + (App.Engine.ServiceMode ? "running as Windows service" : "portable mode");
        _init = false;
    }

    private void Theme_Changed(object sender, SelectionChangedEventArgs e)
    {
        if (_init) return;
        App.Settings.Theme = ((ComboBoxItem)ThemeBox.SelectedItem).Content.ToString()!;
        App.ApplyTheme(App.Settings.Theme);
        App.Settings.Save();
    }

    private void Save_Click(object sender, RoutedEventArgs e)
    {
        var s = App.Settings;
        s.StartWithWindows = StartBox.IsChecked == true;
        s.StartMinimized = MinBox.IsChecked == true;
        s.CloseToTray = TrayBox.IsChecked == true;
        s.AutoUpdate = UpdateBox.IsChecked == true;
        s.Save();
        try { Startup.Apply(s.StartWithWindows); } catch (Exception ex) { MainWindow.ShowError(ex.Message); }
    }

    private void SaveClient_Click(object sender, RoutedEventArgs e)
    {
        App.Settings.GoogleClientId = string.IsNullOrWhiteSpace(ClientIdBox.Text) ? null : ClientIdBox.Text.Trim();
        if (ClientSecretBox.Password.Length > 0 || App.Settings.GoogleClientId == null)
            App.Settings.GoogleClientSecret = ClientSecretBox.Password;
        App.Settings.Save();
        ClientSecretBox.Clear();
        MainWindow.ShowError("Saved. New Google accounts will use this client.");
    }

    private async void Check_Click(object sender, RoutedEventArgs e)
    {
        CheckButton.IsEnabled = false;
        UpdateText.Text = "Checking…";
        try
        {
            _update = await Updater.CheckAsync(CancellationToken.None);
            UpdateText.Text = _update == null ? $"AllCloud {Updater.CurrentText} is up to date." : $"{_update.Tag} is available.";
            InstallButton.Visibility = _update == null ? Visibility.Collapsed : Visibility.Visible;
        }
        catch (Exception ex) { UpdateText.Text = "Could not check: " + ex.Message; }
        finally { CheckButton.IsEnabled = true; }
    }

    private async void Install_Click(object sender, RoutedEventArgs e)
    {
        if (_update == null) return;
        InstallButton.IsEnabled = false;
        try
        {
            await Updater.InstallAsync(_update, new Progress<double>(p => UpdateText.Text = $"Downloading {p:P0}"), CancellationToken.None);
            await ((App)Application.Current).ExitAsync();
        }
        catch (Exception ex) { UpdateText.Text = ex.Message; InstallButton.IsEnabled = true; }
    }

    private void Logs_Click(object sender, RoutedEventArgs e)
    {
        var dir = Path.Combine(App.Engine.DataDir.Length > 0 ? App.Engine.DataDir : EngineClient.UserDataDir, "logs");
        if (Directory.Exists(dir)) Process.Start(new ProcessStartInfo("explorer.exe", dir));
        else MainWindow.ShowError("No logs yet.");
    }

    private void Github_Click(object sender, RoutedEventArgs e) =>
        Process.Start(new ProcessStartInfo($"https://github.com/{Updater.Repo}") { UseShellExecute = true });
}
