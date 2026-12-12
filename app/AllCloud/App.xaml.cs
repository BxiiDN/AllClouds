using System;
using System.IO;
using System.IO.Pipes;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using System.Windows;
using AllCloud.Services;

namespace AllCloud;

public partial class App : Application
{
    private const string InstanceName = "AllCloud.App.SingleInstance";
    private Mutex? _mutex;
    private Tray? _tray;
    private MainWindow? _window;
    private CancellationTokenSource _cts = new();

    public static EngineClient Engine { get; } = new();
    public static AppSettings Settings { get; private set; } = new();
    public static bool Exiting { get; private set; }

    /// <summary>Completes when the built-in engine is running (drives mount in the background).</summary>
    public static Task EngineReady { get; private set; } = Task.CompletedTask;

    private static readonly object LogLock = new();

    /// <summary>Appends a line to %LOCALAPPDATA%\AllCloud\logs\app.log (kept below 2 MB).</summary>
    public static void Log(string text)
    {
        try
        {
            lock (LogLock)
            {
                var dir = Path.Combine(EngineClient.UserDataDir, "logs");
                Directory.CreateDirectory(dir);
                var file = Path.Combine(dir, "app.log");
                if (File.Exists(file) && new FileInfo(file).Length > 2 * 1024 * 1024)
                    File.Move(file, file + ".1", true);
                File.AppendAllText(file, $"{DateTime.Now:yyyy-MM-dd HH:mm:ss} {text}{Environment.NewLine}");
            }
        }
        catch { }
    }

    protected override void OnStartup(StartupEventArgs e)
    {
        base.OnStartup(e);
        // never close the app because of an unexpected error: log it and show it
        DispatcherUnhandledException += (_, args) =>
        {
            Log("UI error: " + args.Exception);
            args.Handled = true;
            try { AllCloud.MainWindow.ShowError("Unexpected error: " + args.Exception.Message + " (details in logs\\app.log)"); } catch { }
        };
        TaskScheduler.UnobservedTaskException += (_, args) => { Log("task error: " + args.Exception); args.SetObserved(); };
        AppDomain.CurrentDomain.UnhandledException += (_, args) => Log("fatal: " + args.ExceptionObject);
        _mutex = new Mutex(true, InstanceName, out bool first);
        if (!first)
        {
            SignalFirstInstance();
            Shutdown();
            return;
        }
        Settings = AppSettings.Load();
        // automated tests: --test-store=ID=DIR uses a local folder as a stand-in cloud account
        foreach (var a in e.Args.Where(a => a.StartsWith("--test-store=", StringComparison.Ordinal)))
        {
            var kv = a["--test-store=".Length..].Split('=', 2);
            if (kv.Length == 2) Engine.TestStores[kv[0]] = kv[1];
        }
        // sign-out / shutdown: unmount safely within the time Windows allows
        SessionEnding += (_, _) => { Exiting = true; Engine.StopAsync().Wait(TimeSpan.FromSeconds(20)); };
        var themeArg = e.Args.FirstOrDefault(a => a.StartsWith("--theme=", StringComparison.Ordinal));
        ApplyTheme(themeArg != null ? themeArg["--theme=".Length..] : Settings.Theme);
        _ = ListenForActivation(_cts.Token);
        EngineReady = Engine.ConnectAsync(CancellationToken.None);
        EngineReady.ContinueWith(t => Log("engine start failed: " + t.Exception?.GetBaseException()), TaskContinuationOptions.OnlyOnFaulted);
        _tray = new Tray(ShowMainWindow, ExitAsync);
        _window = new MainWindow();
        var pageArg = e.Args.FirstOrDefault(a => a.StartsWith("--page=", StringComparison.Ordinal));
        if (pageArg != null) _window.SelectPage(pageArg["--page=".Length..]);
        bool trayStart = e.Args.Contains("--tray") && Settings.StartMinimized;
        if (!trayStart) _window.Show();
        try { AllCloud.Services.Startup.Apply(Settings.StartWithWindows); } catch { }
    }

    public static void ApplyTheme(string theme)
    {
        Current.ThemeMode = theme switch
        {
            "Light" => ThemeMode.Light,
            "Dark" => ThemeMode.Dark,
            _ => ThemeMode.System,
        };
    }

    public void ShowMainWindow()
    {
        if (_window == null) return;
        if (!_window.IsVisible) _window.Show();
        if (_window.WindowState == WindowState.Minimized) _window.WindowState = WindowState.Normal;
        _window.Activate();
    }

    public async Task ExitAsync()
    {
        if (Exiting) return;
        Exiting = true;
        _cts.Cancel();
        _tray?.ShowBusy("Unmounting drives safely…");
        await Engine.StopAsync();
        _tray?.Dispose();
        _window?.Close();
        Shutdown();
    }

    private static void SignalFirstInstance()
    {
        try
        {
            using var c = new NamedPipeClientStream(".", InstanceName, PipeDirection.Out);
            c.Connect(2000);
            c.WriteByte(1);
        }
        catch { }
    }

    private async Task ListenForActivation(CancellationToken ct)
    {
        while (!ct.IsCancellationRequested)
        {
            try
            {
                await using var s = new NamedPipeServerStream(InstanceName, PipeDirection.In, 1, PipeTransmissionMode.Byte, PipeOptions.Asynchronous);
                await s.WaitForConnectionAsync(ct);
                Dispatcher.Invoke(ShowMainWindow);
            }
            catch (OperationCanceledException) { return; }
            catch (IOException) { await Task.Delay(500, ct); }
        }
    }
}
