; upcast.iss - Inno Setup installer for Upcast (Windows).
;
; Issue #8: the installer adds the Windows Defender Firewall inbound allow
; rule for the cast server ports (TCP 5556-5557) so a fresh Windows box
; accepts the TV's inbound media pulls without any manual firewall step.
;
; Why Inno Setup: single-.exe payload, script-based (matches this repo's
; ethos), runs elevated (PrivilegesRequired=admin) and can drive netsh from
; [Run]/[UninstallRun]. If the project later moves to MSI/WiX, port the rule
; to WixFirewallExtension (declarative, self-rollback, MSI-policy friendly) -
; the rule shape below is the contract either tool must keep: name, dir=in,
; action=allow, program-scoped to {app}\upcast.exe, protocol=TCP,
; localport=5556-5557, profile=domain,private ONLY (never public - the Cast
; device and the phone are on the home/LAN (Private) profile; coffee-shop
; networks stay closed).
;
; The rule name below is the single shared constant with the in-app self-heal
; (internal/fs/firewall_windows.go, FirewallRuleName; guarded by the
; TestInstallerSharesFirewallIdentity unit test): re-installs/upgrades run
; delete-then-add under one name so duplicates never stack, and the
; uninstaller removes exactly that rule.

#define AppName "Upcast"
#define AppVersion "0.1.0"
#define AppPublisher "DigitalCyberSoft"
#define AppExeName "upcast-desktop.exe"
#define ServerExeName "upcast.exe"
#define FirewallRuleName "Upcast - Cast server (TCP 5556-5557)"

[Setup]
AppId={{E6E7A61A-CB62-4AFA-A123-C9B4219345ED}
AppName={#AppName}
AppVersion={#AppVersion}
AppPublisher={#AppPublisher}
DefaultDirName={autopf}\Upcast
DefaultGroupName={#AppName}
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputBaseFilename=upcast-setup
Compression=lzma2
SolidCompression=yes
WizardStyle=modern

[Files]
Source: "..\..\desktop\upcast-desktop.exe"; DestDir: "{app}"; Flags: ignoreversion
; The /ui admin bundle (formerly the filesystem public/ dir) is now embedded
; in the server binary via //go:embed (internal/server/public) and served
; loopback-only at /ui/, so the installer no longer ships a public/ tree.
; The server binary (upcast.exe) lands with the server-main work; it is
; compiled in as soon as it exists in the build tree, and the [Run] rule-add
; below then activates via Check: ServerExeInstalled. Until then the in-app
; self-heal (internal/fs) covers portable installs.
#if FileExists("..\..\" + ServerExeName)
Source: "..\..\{#ServerExeName}"; DestDir: "{app}"; Flags: ignoreversion
#endif

[Run]
; Idempotent delete-then-add under the shared rule name. The delete's
; "No rules match" exit code is expected on a first install. [Run] entries
; never fail the install on a non-zero exit code (Inno only logs it), so
; both commands are best-effort by default. The add must be: on
; GPO-managed machines netsh can be overridden by policy, and the install
; must complete regardless (the in-app self-heal and the install guide
; cover the manual/GPO command).
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#FirewallRuleName}"""; Flags: runhidden; Check: ServerExeInstalled
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""{#FirewallRuleName}"" dir=in action=allow program=""{app}\{#ServerExeName}"" protocol=TCP localport=5556-5557 profile=domain,private enable=yes"; Flags: runhidden; Check: ServerExeInstalled
Filename: "{app}\{#AppExeName}"; Description: "Launch Upcast"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#FirewallRuleName}"""; Flags: runhidden

[Code]
// The rule is program-scoped to the server binary; add it only when that
// binary is actually installed (see the [Files] note about the server-main
// follow-up) so the installer never leaves an inert rule behind.
function ServerExeInstalled: Boolean;
begin
  Result := FileExists(ExpandConstant('{app}\upcast.exe'));
end;
