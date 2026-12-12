using System;
using System.IO;
using System.Linq;
using System.Threading.Tasks;
using System.Windows;
using System.Windows.Threading;
using AllCloud.Services;
using Microsoft.Web.WebView2.Core;

namespace AllCloud;

/// <summary>
/// Shows the official TeraBox sign-in page in an InPrivate WebView2. When
/// the session cookie appears, it is handed to the engine (which encrypts
/// it) and the temporary browser profile is deleted.
/// </summary>
public partial class TeraBoxSignInWindow : Window
{
    private readonly DispatcherTimer _poll = new() { Interval = TimeSpan.FromSeconds(1) };
    private readonly string _profile = Path.Combine(EngineClient.UserDataDir, "webview-signin");
    public string? Cookie { get; private set; }

    public TeraBoxSignInWindow()
    {
        InitializeComponent();
        Loaded += async (_, _) => await InitAsync();
        _poll.Tick += async (_, _) => await CheckAsync();
        Closed += (_, _) => Cleanup();
    }

    private async Task InitAsync()
    {
        try
        {
            var env = await CoreWebView2Environment.CreateAsync(null, _profile);
            var opts = env.CreateCoreWebView2ControllerOptions();
            opts.IsInPrivateModeEnabled = true;
            await Web.EnsureCoreWebView2Async(env, opts);
            Web.CoreWebView2.Navigate("https://www.terabox.com/login");
            _poll.Start();
        }
        catch (Exception ex)
        {
            Hint.Text = "Microsoft Edge WebView2 Runtime is required for TeraBox sign-in: " + ex.Message;
        }
    }

    private async Task CheckAsync()
    {
        if (Web.CoreWebView2 == null) return;
        var cookies = await Web.CoreWebView2.CookieManager.GetCookiesAsync("https://www.terabox.com");
        if (!cookies.Any(c => c.Name == "ndus" && !string.IsNullOrEmpty(c.Value))) return;
        _poll.Stop();
        Cookie = string.Join("; ", cookies.Select(c => $"{c.Name}={c.Value}"));
        DialogResult = true;
    }

    private void Cancel_Click(object sender, RoutedEventArgs e) => DialogResult = false;

    private void Cleanup()
    {
        _poll.Stop();
        try { Web.Dispose(); } catch { }
        // the profile only exists for the duration of the sign-in
        Task.Run(async () =>
        {
            for (int i = 0; i < 10; i++)
            {
                try { if (Directory.Exists(_profile)) Directory.Delete(_profile, true); return; }
                catch { await Task.Delay(1000); }
            }
        });
    }
}
