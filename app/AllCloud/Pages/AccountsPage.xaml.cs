using System;
using System.Threading;
using System.Windows;
using System.Windows.Controls;
using AllCloud.Models;
using AllCloud.Services;

namespace AllCloud.Pages;

public partial class AccountsPage : UserControl
{
    private CancellationTokenSource? _cts;

    public AccountsPage()
    {
        InitializeComponent();
        MainWindow.StatusUpdated += s =>
        {
            List.ItemsSource = s.Accounts;
            Empty.Visibility = s.Accounts.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        };
    }

    private void SetBusy(string? text)
    {
        Busy.Visibility = text == null ? Visibility.Collapsed : Visibility.Visible;
        BusyText.Text = text ?? "";
        AddGoogle.IsEnabled = AddTeraBox.IsEnabled = text == null;
    }

    private async void AddGoogle_Click(object sender, RoutedEventArgs e)
    {
        _cts = new CancellationTokenSource();
        SetBusy("Waiting for Google sign-in…");
        try
        {
            var blob = await GoogleSignIn.AuthorizeAsync(App.Settings.GoogleClientId, App.Settings.GoogleClientSecret, _cts.Token);
            SetBusy("Checking the account…");
            await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/add", new { provider = "drive", authblob = blob, label = NextLabel("Google Drive") }));
        }
        catch (OperationCanceledException) { }
        catch (Exception ex) { MainWindow.ShowError(ex.Message); }
        finally { SetBusy(null); }
    }

    private async void AddTeraBox_Click(object sender, RoutedEventArgs e)
    {
        var w = new TeraBoxSignInWindow { Owner = Window.GetWindow(this) };
        if (w.ShowDialog() != true || string.IsNullOrEmpty(w.Cookie)) return;
        SetBusy("Checking the TeraBox account…");
        try
        {
            await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/add", new { provider = "terabox", cookie = w.Cookie, label = NextLabel("TeraBox") }));
        }
        finally { SetBusy(null); }
    }

    private static string NextLabel(string provider)
    {
        int n = 1;
        if (MainWindow.Last != null)
            foreach (var a in MainWindow.Last.Accounts) if (a.ProviderName == provider) n++;
        return n == 1 ? provider : $"{provider} {n}";
    }

    private void Cancel_Click(object sender, RoutedEventArgs e) => _cts?.Cancel();

    private async void Reauth_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not AccountStatus a) return;
        if (a.Provider == "drive")
        {
            _cts = new CancellationTokenSource();
            SetBusy($"Waiting for Google sign-in for {a.Label}…");
            try
            {
                var blob = await GoogleSignIn.AuthorizeAsync(App.Settings.GoogleClientId, App.Settings.GoogleClientSecret, _cts.Token);
                SetBusy("Checking the account…");
                await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/reauth", new { id = a.Id, authblob = blob }));
            }
            catch (OperationCanceledException) { }
            catch (Exception ex) { MainWindow.ShowError(ex.Message); }
            finally { SetBusy(null); }
        }
        else if (a.Provider == "terabox")
        {
            var w = new TeraBoxSignInWindow { Owner = Window.GetWindow(this) };
            if (w.ShowDialog() != true || string.IsNullOrEmpty(w.Cookie)) return;
            SetBusy("Checking the TeraBox account…");
            try { await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/reauth", new { id = a.Id, cookie = w.Cookie })); }
            finally { SetBusy(null); }
        }
    }

    private async void Rename_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not AccountStatus a) return;
        var name = InputDialog.Ask(Window.GetWindow(this), "Rename account", "Name", a.Label);
        if (string.IsNullOrWhiteSpace(name)) return;
        await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/rename", new { id = a.Id, label = name.Trim() }));
    }

    private async void Remove_Click(object sender, RoutedEventArgs e)
    {
        if ((sender as Button)?.Tag is not AccountStatus a) return;
        var r = MessageBox.Show(Window.GetWindow(this)!,
            $"Remove \"{a.Label}\" from AllCloud?\n\nThe stored session is deleted from this PC. Files in the cloud account are not touched.",
            "Remove account", MessageBoxButton.OKCancel, MessageBoxImage.Question);
        if (r != MessageBoxResult.OK) return;
        await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/account/remove", new { id = a.Id }));
    }
}
