; AllCloud installer (Inno Setup 6)
#ifndef AppVersion
  #define AppVersion "0.1.0"
#endif
#ifndef SourceDir
  #define SourceDir "..\dist\app"
#endif
#ifndef WinFspMsi
  #define WinFspMsi "..\dist\winfsp.msi"
#endif

[Setup]
AppId={{6C1F9B7E-3A55-4E0F-9C2D-5A11C10D0001}
AppName=AllCloud
AppVersion={#AppVersion}
AppPublisher=AllCloud contributors
AppPublisherURL=https://github.com/BxiiDN/AllClouds
AppSupportURL=https://github.com/BxiiDN/AllClouds/issues
AppUpdatesURL=https://github.com/BxiiDN/AllClouds/releases
DefaultDirName={autopf}\AllCloud
DefaultGroupName=AllCloud
DisableProgramGroupPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0.17763
OutputDir=..\dist
OutputBaseFilename=AllCloud-Setup
SetupIconFile=..\assets\allcloud.ico
UninstallDisplayIcon={app}\AllCloud.exe
LicenseFile=..\LICENSE
WizardStyle=modern
Compression=lzma2/max
SolidCompression=yes
CloseApplications=yes
RestartApplications=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"

[Files]
Source: "{#SourceDir}\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs
Source: "{#WinFspMsi}"; DestDir: "{tmp}"; DestName: "winfsp.msi"; Flags: deleteafterinstall; Check: NeedsWinFsp

[Icons]
Name: "{autoprograms}\AllCloud"; Filename: "{app}\AllCloud.exe"
Name: "{autodesktop}\AllCloud"; Filename: "{app}\AllCloud.exe"; Tasks: desktopicon

[Run]
Filename: "msiexec.exe"; Parameters: "/i ""{tmp}\winfsp.msi"" /qn INSTALLLEVEL=1000"; StatusMsg: "Installing WinFsp (file system driver)..."; Flags: waituntilterminated; Check: NeedsWinFsp
; earlier development builds used a separate service; remove it if present
Filename: "{sys}\sc.exe"; Parameters: "delete AllCloudEngine"; Flags: runhidden waituntilterminated
Filename: "{app}\AllCloud.exe"; Description: "{cm:LaunchProgram,AllCloud}"; Flags: nowait postinstall skipifsilent runasoriginaluser
Filename: "{app}\AllCloud.exe"; Parameters: "--tray"; Flags: nowait runasoriginaluser; Check: WizardSilent

[Registry]
; start AllCloud (and mount drives) when the user signs in; the app can turn this off in Settings
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "AllCloud"; ValueData: """{app}\AllCloud.exe"" --tray"; Flags: uninsdeletevalue

[UninstallDelete]
Type: filesandordirs; Name: "{app}"

[Code]
function NeedsWinFsp(): Boolean;
var
  Dir: String;
begin
  Result := not RegQueryStringValue(HKLM32, 'SOFTWARE\WinFsp', 'InstallDir', Dir);
end;

procedure StopEngine();
var
  Code: Integer;
  I: Integer;
begin
  { legacy service of development builds (safe unmount: it uploads pending data before it stops) }
  Exec(ExpandConstant('{sys}\sc.exe'), 'stop AllCloudEngine', '', SW_HIDE, ewWaitUntilTerminated, Code);
  for I := 1 to 120 do
  begin
    Exec(ExpandConstant('{cmd}'), '/c sc query AllCloudEngine | find "STOPPED"', '', SW_HIDE, ewWaitUntilTerminated, Code);
    if Code = 0 then Break;
    Exec(ExpandConstant('{cmd}'), '/c sc query AllCloudEngine', '', SW_HIDE, ewWaitUntilTerminated, Code);
    if Code <> 0 then Break;
    Sleep(1000);
  end;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  StopEngine();
  Result := '';
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
    StopEngine();
  if CurUninstallStep = usPostUninstall then
  begin
    if MsgBox('Also delete AllCloud settings, saved sign-ins and the drive metadata on this PC?' + #13#10#13#10 +
              'Files stored in Google Drive / TeraBox are not deleted. Keep this data if you plan to reinstall AllCloud and use the same drives again.',
              mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
    begin
      DelTree(ExpandConstant('{commonappdata}\AllCloud'), True, True, True);
      DelTree(ExpandConstant('{localappdata}\AllCloud'), True, True, True);
    end;
  end;
end;
