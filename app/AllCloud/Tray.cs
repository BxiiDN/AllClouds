using System;
using System.Drawing;
using System.Reflection;
using System.Threading.Tasks;
using System.Windows.Forms;

namespace AllCloud;

/// <summary>Notification area icon with the main actions.</summary>
public sealed class Tray : IDisposable
{
    private readonly NotifyIcon _icon;

    public Tray(Action open, Func<Task> exit)
    {
        var menu = new ContextMenuStrip();
        menu.Items.Add("Open AllCloud", null, (_, _) => open());
        menu.Items.Add(new ToolStripSeparator());
        menu.Items.Add("Mount all drives", null, async (_, _) => await MainWindow.MountAllAsync(true));
        menu.Items.Add("Unmount all drives", null, async (_, _) => await MainWindow.MountAllAsync(false));
        menu.Items.Add(new ToolStripSeparator());
        menu.Items.Add("Exit", null, async (_, _) => await exit());
        _icon = new NotifyIcon
        {
            Text = "AllCloud",
            Icon = LoadIcon(),
            ContextMenuStrip = menu,
            Visible = true,
        };
        _icon.MouseClick += (_, e) => { if (e.Button == MouseButtons.Left) open(); };
    }

    private static Icon LoadIcon()
    {
        bool light = true;
        try
        {
            using var k = Microsoft.Win32.Registry.CurrentUser.OpenSubKey(@"Software\Microsoft\Windows\CurrentVersion\Themes\Personalize");
            light = (k?.GetValue("SystemUsesLightTheme") as int? ?? 1) == 1;
        }
        catch { }
        var s = Assembly.GetExecutingAssembly().GetManifestResourceStream(light ? "tray-light.ico" : "tray-dark.ico");
        return s != null ? new Icon(s, SystemInformation.SmallIconSize) : SystemIcons.Application;
    }

    public void ShowBusy(string text)
    {
        _icon.Text = text.Length > 60 ? text[..60] : text;
    }

    public void Notify(string title, string text)
    {
        _icon.BalloonTipTitle = title;
        _icon.BalloonTipText = text;
        _icon.ShowBalloonTip(5000);
    }

    public void Dispose()
    {
        _icon.Visible = false;
        _icon.Dispose();
    }
}
