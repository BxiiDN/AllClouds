using System;
using Microsoft.Win32;

namespace AllCloud.Services;

/// <summary>Starts the app (tray) when the user signs in.</summary>
public static class Startup
{
    private const string RunKey = @"Software\Microsoft\Windows\CurrentVersion\Run";

    public static void Apply(bool enabled)
    {
        using var key = Registry.CurrentUser.CreateSubKey(RunKey);
        if (enabled)
            key.SetValue("AllCloud", $"\"{Environment.ProcessPath}\" --tray");
        else
            key.DeleteValue("AllCloud", false);
    }
}
