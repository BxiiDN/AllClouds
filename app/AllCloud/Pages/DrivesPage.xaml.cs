using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Linq;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Media;
using AllCloud.Models;

namespace AllCloud.Pages;

public partial class DrivesPage : UserControl
{
    private string _accountsKey = "";

    public DrivesPage()
    {
        InitializeComponent();
        MainWindow.StatusUpdated += OnStatus;
        Loaded += async (_, _) => await LoadLettersAsync();
    }

    private bool _loadingLetters;

    private async System.Threading.Tasks.Task LoadLettersAsync()
    {
        _loadingLetters = true;
        try
        {
            var r = await App.Engine.CallAsync("allcloud/letters");
            var letters = r?["letters"]?.AsArray().Select(x => x!.GetValue<string>()).ToList() ?? new List<string>();
            var used = MainWindow.Last?.Drives.Select(d => d.Letter).ToHashSet() ?? new HashSet<string>();
            LetterBox.ItemsSource = letters.Where(l => !used.Contains(l)).Select(l => l + ":").ToList();
            var pref = new[] { "X:", "Y:", "Z:" }.FirstOrDefault(l => ((List<string>)LetterBox.ItemsSource).Contains(l));
            LetterBox.SelectedItem = pref ?? ((List<string>)LetterBox.ItemsSource).LastOrDefault();
        }
        catch { }
        finally { _loadingLetters = false; }
    }

    private void OnStatus(EngineStatus s)
    {
        if (LetterBox.ItemsSource == null && !_loadingLetters) _ = LoadLettersAsync();
        List.ItemsSource = s.Drives;
        Empty.Visibility = s.Drives.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        var key = string.Join(",", s.Accounts.Select(a => a.Id + a.Label + (a.Total > 0)));
        if (key != _accountsKey)
        {
            _accountsKey = key;
            AccountChecks.ItemsSource = s.Accounts;
        }
        NoAccounts.Visibility = s.Accounts.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        CreateButton.IsEnabled = s.Accounts.Count > 0;
    }

    private IEnumerable<string> SelectedAccounts()
    {
        foreach (var cb in FindChildren<CheckBox>(AccountChecks))
            if (cb.IsChecked == true && cb.Tag is string id) yield return id;
    }

    private static IEnumerable<T> FindChildren<T>(DependencyObject root) where T : DependencyObject
    {
        for (int i = 0; i < VisualTreeHelper.GetChildrenCount(root); i++)
        {
            var c = VisualTreeHelper.GetChild(root, i);
            if (c is T t) yield return t;
            foreach (var x in FindChildren<T>(c)) yield return x;
        }
    }

    private async void Create_Click(object sender, RoutedEventArgs e)
    {
        var accounts = SelectedAccounts().ToList();
        if (accounts.Count == 0) { MainWindow.ShowError("Select at least one account."); return; }
        if (LetterBox.SelectedItem is not string letter) { MainWindow.ShowError("Choose a free drive letter."); return; }
        var bs = int.Parse((string)((ComboBoxItem)BlockBox.SelectedItem).Tag);
        CreateButton.IsEnabled = false;
        try
        {
            await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/create", new
            {
                name = NameBox.Text.Trim(), letter = letter.TrimEnd(':'), accounts, blockSizeMiB = bs,
                autoMount = AutoMountBox.IsChecked == true, mount = true
            }));
            await LoadLettersAsync();
        }
        finally { CreateButton.IsEnabled = true; }
    }

    public sealed record Found(string Id, string Text, bool CanAttach);

    private async void Find_Click(object sender, RoutedEventArgs e)
    {
        FindButton.IsEnabled = false;
        try
        {
            var r = await App.Engine.CallAsync("allcloud/drive/discover");
            var list = new List<Found>();
            foreach (var d in r?["drives"]?.AsArray() ?? new System.Text.Json.Nodes.JsonArray())
            {
                var id = d!["id"]!.GetValue<string>();
                var bs = d["blockSize"]?.GetValue<long>() ?? 0;
                var err = d["error"]?.GetValue<string>();
                var n = d["accounts"]?.AsArray().Count ?? 0;
                list.Add(new Found(id, err == null ? $"Drive {id} · {n} account(s) · {bs / (1024 * 1024)} MiB blocks" : $"Drive {id} · cannot be read: {err}", err == null));
            }
            FoundList.ItemsSource = list;
            if (list.Count == 0) MainWindow.ShowError("No other AllCloud drives were found in your accounts.");
        }
        catch (Exception ex) { MainWindow.ShowError(ex.Message); }
        finally { FindButton.IsEnabled = true; }
    }

    private async void Attach_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not string id) return;
        if (LetterBox.SelectedItem is not string letter) { MainWindow.ShowError("Choose a free drive letter above."); return; }
        if (await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/attach", new { id, name = NameBox.Text.Trim(), letter = letter.TrimEnd(':') })))
        {
            FoundList.ItemsSource = null;
            await LoadLettersAsync();
        }
    }

    private static DriveStatus? D(object sender) => (sender as Button)?.Tag as DriveStatus;

    private async void Mount_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is { } d) await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/mount", new { id = d.Id }));
    }

    private async void Unmount_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is not { } d) return;
        ((Button)sender).IsEnabled = false;
        try { await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/unmount", new { id = d.Id })); }
        finally { ((Button)sender).IsEnabled = true; }
    }

    private void Open_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is { IsMounted: true } d) Process.Start(new ProcessStartInfo("explorer.exe", d.Letter + ":\\"));
    }

    private async void Sync_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is { } d) await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/sync", new { id = d.Id }));
    }

    private async void Rename_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is not { } d) return;
        var name = InputDialog.Ask(Window.GetWindow(this), "Rename drive", "Name", d.Name);
        if (string.IsNullOrWhiteSpace(name)) return;
        await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/update", new { id = d.Id, name = name.Trim(), autoMount = d.AutoMount }));
    }

    private async void Delete_Click(object sender, RoutedEventArgs e)
    {
        if (D(sender) is not { } d) return;
        if (d.IsMounted) { MainWindow.ShowError("Unmount the drive first."); return; }
        var confirm = InputDialog.Ask(Window.GetWindow(this), "Remove drive",
            $"Removing {d.Title} permanently deletes all of its files from the cloud accounts.\nThis cannot be undone. Type the drive letter ({d.Letter}) to confirm.", "");
        if (!string.Equals(confirm?.Trim().TrimEnd(':'), d.Letter, StringComparison.OrdinalIgnoreCase)) return;
        await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/drive/delete", new { id = d.Id, purge = true }));
    }
}
