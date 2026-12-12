using System;
using System.Collections.Generic;
using System.Linq;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Media;
using AllCloud.Models;

namespace AllCloud.Pages;

public partial class DashboardPage : UserControl
{
    private const int Samples = 120;
    private readonly Queue<(double down, double up)> _history = new();
    private long _lastDown = -1, _lastUp = -1, _lastTime;

    public DashboardPage()
    {
        InitializeComponent();
        MainWindow.StatusUpdated += OnStatus;
    }

    private void OnStatus(EngineStatus s)
    {
        long down = 0, up = 0, cache = 0, dirty = 0, pending = 0, errors = 0, dedup = 0;
        foreach (var d in s.Drives.Where(d => d.Stats != null))
        {
            down += d.Stats!.BytesDownloaded;
            up += d.Stats.BytesUploaded;
            cache += d.Stats.CacheBytes;
            dirty += d.Stats.DirtyBytes;
            pending += d.Stats.PendingUploads;
            errors += d.Stats.Errors;
            dedup += d.Stats.DedupBytes;
        }
        double dRate = 0, uRate = 0;
        if (_lastDown >= 0 && s.Time > _lastTime)
        {
            var dt = (s.Time - _lastTime) / 1000.0;
            dRate = Math.Max(0, (down - _lastDown) / dt);
            uRate = Math.Max(0, (up - _lastUp) / dt);
        }
        if (_lastDown < 0 || s.Time > _lastTime)
        {
            _lastDown = down; _lastUp = up; _lastTime = s.Time;
            _history.Enqueue((dRate, uRate));
            while (_history.Count > Samples) _history.Dequeue();
        }
        DownValue.Text = Format.Speed(dRate);
        UpValue.Text = Format.Speed(uRate);
        DownDetail.Text = $"RAM cache {Format.Bytes(cache)}";
        UpDetail.Text = dirty > 0 || pending > 0 ? $"{Format.Bytes(dirty)} waiting in RAM · {pending} upload(s) running" : $"All data stored in the cloud · deduplicated {Format.Bytes(dedup)}";

        long total = s.Accounts.Where(a => a.Total > 0).Sum(a => a.Total);
        long used = s.Accounts.Where(a => a.Used > 0).Sum(a => a.Used);
        CapacityValue.Text = total > 0 ? Format.Bytes(total - used) + " free" : "–";
        CapacityBar.Value = total > 0 ? 100.0 * used / total : 0;
        CapacityDetail.Text = total > 0 ? $"{Format.Bytes(used)} used of {Format.Bytes(total)}" : "Add an account to see capacity";

        int online = s.Accounts.Count(a => a.Status == "online");
        ConnValue.Text = s.Accounts.Count == 0 ? "No accounts" : $"{online} of {s.Accounts.Count} online";
        var lat = s.Accounts.Where(a => a.LatencyMs > 0).Select(a => a.LatencyMs).DefaultIfEmpty(0).Average();
        ConnDetail.Text = (lat > 0 ? $"Average latency {lat:0} ms" : "Latency not measured yet") + (errors > 0 ? $" · {errors} retried request(s)" : "");

        DriveList.ItemsSource = s.Drives;
        NoDrives.Visibility = s.Drives.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        AccountList.ItemsSource = s.Accounts;
        DrawChart();
    }

    private void Chart_SizeChanged(object sender, SizeChangedEventArgs e) => DrawChart();

    private void DrawChart()
    {
        double w = Chart.ActualWidth, h = Chart.ActualHeight;
        if (w <= 0 || h <= 0) return;
        var data = _history.ToArray();
        double max = Math.Max(1, data.Select(x => Math.Max(x.down, x.up)).DefaultIfEmpty(0).Max());
        ChartMax.Text = Format.Speed(max);
        PointCollection Line(Func<(double down, double up), double> sel)
        {
            var pts = new PointCollection();
            for (int i = 0; i < data.Length; i++)
            {
                double x = w - (data.Length - 1 - i) * (w / (Samples - 1));
                double y = h - 2 - sel(data[i]) / max * (h - 22);
                pts.Add(new Point(x, y));
            }
            return pts;
        }
        DownLine.Points = Line(x => x.down);
        UpLine.Points = Line(x => x.up);
    }
}
