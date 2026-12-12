using System;
using System.Linq;
using System.Windows;
using System.Windows.Controls;
using AllCloud.Models;

namespace AllCloud.Pages;

public partial class PerformancePage : UserControl
{
    private bool _loaded;
    private string _mode = "balanced";
    private const long MB = 1024 * 1024;

    public PerformancePage()
    {
        InitializeComponent();
        MainWindow.StatusUpdated += OnStatus;
    }

    private void OnStatus(EngineStatus s)
    {
        long cache = s.Drives.Where(d => d.Stats != null).Sum(d => d.Stats!.CacheBytes);
        long dirty = s.Drives.Where(d => d.Stats != null).Sum(d => d.Stats!.DirtyBytes);
        Current.Text = $"In use now: {Format.Bytes(cache)} read cache, {Format.Bytes(dirty)} not yet uploaded.";
        if (_loaded) return;
        _loaded = true;
        _mode = s.Settings.Mode;
        (s.Settings.Mode switch { "gaming" => Gaming, "lowmemory" => LowMemory, _ => Balanced }).IsChecked = true;
        var t = s.Tuning;
        CustomBox.IsChecked = s.Settings.Tuning != null;
        CacheSlider.Value = t.ReadCacheBytes / MB;
        DirtySlider.Value = t.DirtyBytes / MB;
        AheadSlider.Value = t.ReadAheadMax / MB;
        DownSlider.Value = t.Downloaders;
        UpSlider.Value = t.Uploaders;
        TraceBox.IsChecked = t.PredictiveTrace;
        DownLimit.Text = s.Settings.DownloadLimitKBps.ToString();
        UpLimit.Text = s.Settings.UploadLimitKBps.ToString();
    }

    private void Mode_Checked(object sender, RoutedEventArgs e) => _mode = (string)((RadioButton)sender).Tag;
    private void Custom_Changed(object sender, RoutedEventArgs e) => CustomGrid.IsEnabled = CustomBox.IsChecked == true;

    private async void Apply_Click(object sender, RoutedEventArgs e)
    {
        long.TryParse(DownLimit.Text, out var dl);
        long.TryParse(UpLimit.Text, out var ul);
        object? tuning = null;
        if (CustomBox.IsChecked == true)
        {
            var baseT = MainWindow.Last?.Tuning ?? new Tuning();
            tuning = new
            {
                mode = _mode,
                readCacheBytes = (long)CacheSlider.Value * MB,
                dirtyBytes = (long)DirtySlider.Value * MB,
                readAheadMin = Math.Max(256 * 1024, baseT.ReadAheadMin),
                readAheadMax = (long)AheadSlider.Value * MB,
                downloaders = (int)DownSlider.Value,
                uploaders = (int)UpSlider.Value,
                writeBackDelay = baseT.WriteBackDelay,
                packThreshold = baseT.PackThreshold,
                packTarget = baseT.PackTarget,
                predictiveTrace = TraceBox.IsChecked == true,
            };
        }
        if (await MainWindow.RunAsync(() => App.Engine.CallAsync("allcloud/settings/set", new
            {
                mode = _mode, tuning, downloadLimitKBps = Math.Max(0, dl), uploadLimitKBps = Math.Max(0, ul)
            })))
            _loaded = false;
    }
}
