; fastvideo SRT streamer setup. Built by installer\build-setup.ps1, which passes the version
; from the VERSION file: ISCC /DMyAppVersion=0.1.0 fastvideo_srt_streamer.iss

#ifndef MyAppVersion
  #error Build with build-setup.ps1 (it passes MyAppVersion)
#endif

#define MyAppName "fastvideo SRT streamer"
#define MyAppExe "fastvideo-streamer.exe"
#define MyRuleName "fastvideo SRT streamer (OMT)"

[Setup]
AppId={{8F3B6C1E-2A7D-4E59-9C84-5D1B7A30E6F2}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
VersionInfoVersion={#MyAppVersion}.0
AppVerName={#MyAppName} {#MyAppVersion}
AppPublisher=Peter Aellig
; The program only reads its folder. Settings and log go to the places Windows has for them:
; %APPDATA%\FastVideoStreamer\config.json, %LOCALAPPDATA%\FastVideoStreamer\.
DefaultDirName={autopf}\fastvideo SRT streamer
DisableProgramGroupPage=yes
PrivilegesRequired=admin
; Only for testing without administrator rights: setup /CURRENTUSER
PrivilegesRequiredOverridesAllowed=commandline
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0.17763
OutputDir=..\dist
OutputBaseFilename=fastvideo-SRT-streamer-Setup-{#MyAppVersion}
SetupIconFile=..\logo\fast_video_SRT.ico
UninstallDisplayIcon={app}\{#MyAppExe}
UninstallDisplayName={#MyAppName}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
; A running streamer is closed before its files are replaced (and before uninstalling).
CloseApplications=yes
RestartApplications=no

[Languages]
Name: "en"; MessagesFile: "compiler:Default.isl"; InfoAfterFile: "info_en.txt"
Name: "de"; MessagesFile: "compiler:Languages\German.isl"; InfoAfterFile: "info_de.txt"

[CustomMessages]
en.TaskDesktop=Desktop shortcut
de.TaskDesktop=Verknüpfung auf dem Desktop
en.TaskFirewall=Windows Firewall: allow incoming connections for the OMT output
de.TaskFirewall=Windows-Firewall: eingehende Verbindungen für den OMT-Ausgang erlauben
en.GroupOther=Other:
de.GroupOther=Weiteres:
en.StartNow=Start fastvideo SRT streamer
de.StartNow=fastvideo SRT streamer starten
en.NoWebView=The Microsoft Edge WebView2 runtime was not found. The window of the program needs it.%n%nInstall "WebView2 Runtime (Evergreen)" from Microsoft before starting the program.
de.NoWebView=Die Microsoft-Edge-WebView2-Laufzeit wurde nicht gefunden. Das Fenster des Programms braucht sie.%n%nVor dem Programmstart die «WebView2 Runtime (Evergreen)» von Microsoft installieren.

[Tasks]
Name: "desktopicon"; Description: "{cm:TaskDesktop}"; GroupDescription: "{cm:GroupOther}"
; SRT needs no rule: every connection is a caller. OMT receivers connect to this PC.
Name: "firewall"; Description: "{cm:TaskFirewall}"; GroupDescription: "{cm:GroupOther}"; Check: IsAdminInstallMode

[InstallDelete]
; FFmpeg DLLs carry their major version in the name; old ones must not stay behind after an update.
Type: files; Name: "{app}\av*.dll"
Type: files; Name: "{app}\sw*.dll"

[Files]
Source: "payload\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs

[Icons]
Name: "{autoprograms}\{#MyAppName}"; Filename: "{app}\{#MyAppExe}"
Name: "{autodesktop}\{#MyAppName}"; Filename: "{app}\{#MyAppExe}"; Tasks: desktopicon

[Run]
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#MyRuleName}"""; Flags: runhidden; Tasks: firewall
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""{#MyRuleName}"" dir=in action=allow program=""{app}\streamer-media.exe"" enable=yes profile=any"; Flags: runhidden; Tasks: firewall
Filename: "{app}\{#MyAppExe}"; Description: "{cm:StartNow}"; Flags: nowait postinstall skipifsilent runasoriginaluser

[UninstallRun]
; The media processes end with the program (job object).
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM {#MyAppExe}"; Flags: runhidden; RunOnceId: "KillStreamer"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#MyRuleName}"""; Flags: runhidden; RunOnceId: "DelFirewallRule"; Check: IsAdminInstallMode

; Settings and log in %APPDATA% / %LOCALAPPDATA% stay after uninstalling: they hold the targets,
; stream IDs and passphrases, and a new installation picks them up again.

[Code]
function HasWebView2(): Boolean;
var
  V: String;
begin
  Result :=
    (RegQueryStringValue(HKLM32, 'SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}', 'pv', V) and (V <> '') and (V <> '0.0.0.0')) or
    (RegQueryStringValue(HKCU, 'SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}', 'pv', V) and (V <> '') and (V <> '0.0.0.0'));
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if (CurStep = ssPostInstall) and not HasWebView2() then
    SuppressibleMsgBox(CustomMessage('NoWebView'), mbInformation, MB_OK, IDOK);
end;
