[CmdletBinding()]
param(
    [string]$Account = "tim@advancedmetalresearch.com",
    [string]$Profile = "",
    [string]$SourceUserDataDir = (Join-Path $env:LOCALAPPDATA "Google\Chrome\User Data"),
    [string]$UserDataDir = (Join-Path $env:LOCALAPPDATA "Google\Chrome\DebugUserData"),
    [int]$DebugPort = 9222,
    [string]$Url = "about:blank",
    [switch]$Fullscreen,
    [switch]$Inspect,
    [switch]$ResyncProfile,
    [switch]$CloseExisting,
    [string]$InteractiveTask = "",
    [string]$ReceiptPath = "",
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

# Default to Fullscreen when caller didn't explicitly pass -Fullscreen:$false
if (-not $PSBoundParameters.ContainsKey("Fullscreen")) {
    $Fullscreen = $true
}

function Find-ChromeExe {
    $candidates = @(
        "C:\Program Files\Google\Chrome\Application\chrome.exe",
        "C:\Program Files (x86)\Google\Chrome\Application\chrome.exe",
        (Join-Path $env:LOCALAPPDATA "Google\Chrome\Application\chrome.exe")
    )
    foreach ($p in $candidates) {
        if (Test-Path -LiteralPath $p) {
            return $p
        }
    }
    throw "Chrome executable not found in standard locations."
}

function Resolve-ChromeProfile {
    param(
        [string]$DataDir,
        [string]$AccountEmail,
        [string]$ExplicitProfile
    )
    if ($ExplicitProfile -and $ExplicitProfile.Trim() -ne "") {
        return $ExplicitProfile.Trim()
    }
    if (-not $AccountEmail -or $AccountEmail.Trim() -eq "") {
        return "Default"
    }
    $localStatePath = Join-Path $DataDir "Local State"
    if (-not (Test-Path -LiteralPath $localStatePath)) {
        throw "Chrome Local State not found at $localStatePath"
    }
    $ls = Get-Content -LiteralPath $localStatePath -Raw -Encoding UTF8 | ConvertFrom-Json
    $cache = $ls.profile.info_cache
    if ($null -eq $cache) {
        throw "Chrome Local State has no profile.info_cache"
    }
    foreach ($prop in ($cache.PSObject.Properties | Sort-Object Name)) {
        $un = ""
        if ($null -ne $prop.Value.user_name) {
            $un = [string]$prop.Value.user_name
        }
        if ($un.Trim().ToLowerInvariant() -eq $AccountEmail.Trim().ToLowerInvariant()) {
            return [string]$prop.Name
        }
    }
    throw "No Chrome profile found for account '$AccountEmail' in $localStatePath"
}

function Get-MonitorList {
    if (-not ("AutoscreenWin32" -as [type])) {
        Add-Type -TypeDefinition @"
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text;

public class AutoscreenWin32 {
    [StructLayout(LayoutKind.Sequential)]
    public struct RECT {
        public int Left, Top, Right, Bottom;
    }
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    public struct MONITORINFOEX {
        public uint cbSize;
        public RECT rcMonitor;
        public RECT rcWork;
        public uint dwFlags;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 32)]
        public string szDevice;
    }
    public delegate bool MonitorEnumProc(IntPtr hMonitor, IntPtr hdcMonitor, ref RECT lprcMonitor, IntPtr dwData);
    public delegate bool EnumWindowsProc(IntPtr hWnd, IntPtr lParam);

    [DllImport("user32.dll")] public static extern bool SetProcessDpiAwarenessContext(IntPtr value);
    [DllImport("user32.dll")] public static extern bool EnumDisplayMonitors(IntPtr hdc, IntPtr lprcClip, MonitorEnumProc lpfnEnum, IntPtr dwData);
    [DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern bool GetMonitorInfo(IntPtr hMonitor, ref MONITORINFOEX lpmi);
    [DllImport("shcore.dll")] public static extern int GetDpiForMonitor(IntPtr hmonitor, int dpiType, out uint dpiX, out uint dpiY);
    [DllImport("user32.dll")] public static extern bool EnumWindows(EnumWindowsProc lpEnumFunc, IntPtr lParam);
    [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr hWnd);
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr hWnd, out uint lpdwProcessId);
    [DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern int GetClassName(IntPtr hWnd, StringBuilder lpClassName, int nMaxCount);
    [DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern int GetWindowText(IntPtr hWnd, StringBuilder lpString, int nMaxCount);
    [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hWnd, out RECT lpRect);
    [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr hWnd, IntPtr hWndInsertAfter, int X, int Y, int cx, int cy, uint uFlags);
    [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr hWnd, int nCmdShow);
    [DllImport("user32.dll")] public static extern IntPtr MonitorFromWindow(IntPtr hwnd, uint dwFlags);
    [DllImport("user32.dll")] public static extern IntPtr GetThreadDesktop(uint tid);
    [DllImport("kernel32.dll")] public static extern uint GetCurrentThreadId();
    [DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern bool GetUserObjectInformationW(IntPtr h, int idx, StringBuilder buf, uint len, out uint needed);

    public class MonitorItem {
        public string Device;
        public bool Primary;
        public int X, Y, Width, Height;
        public int WorkX, WorkY, WorkWidth, WorkHeight;
        public uint DpiX, DpiY;
        public double Scale;
    }

    public static string CurrentDesktopName() {
        var sb = new StringBuilder(256);
        uint n;
        IntPtr h = GetThreadDesktop(GetCurrentThreadId());
        return GetUserObjectInformationW(h, 2, sb, 512, out n) ? sb.ToString() : "";
    }

    public static List<MonitorItem> GetMonitors() {
        try { SetProcessDpiAwarenessContext(new IntPtr(-4)); } catch {}
        var list = new List<MonitorItem>();
        EnumDisplayMonitors(IntPtr.Zero, IntPtr.Zero, delegate(IntPtr hMon, IntPtr hdc, ref RECT r, IntPtr data) {
            var mi = new MONITORINFOEX();
            mi.cbSize = (uint)Marshal.SizeOf(typeof(MONITORINFOEX));
            if (GetMonitorInfo(hMon, ref mi)) {
                uint dx = 96, dy = 96;
                try { GetDpiForMonitor(hMon, 0, out dx, out dy); } catch {}
                if (dx == 0) dx = 96;
                if (dy == 0) dy = 96;
                list.Add(new MonitorItem {
                    Device = mi.szDevice,
                    Primary = (mi.dwFlags & 1) != 0,
                    X = mi.rcMonitor.Left,
                    Y = mi.rcMonitor.Top,
                    Width = mi.rcMonitor.Right - mi.rcMonitor.Left,
                    Height = mi.rcMonitor.Bottom - mi.rcMonitor.Top,
                    WorkX = mi.rcWork.Left,
                    WorkY = mi.rcWork.Top,
                    WorkWidth = mi.rcWork.Right - mi.rcWork.Left,
                    WorkHeight = mi.rcWork.Bottom - mi.rcWork.Top,
                    DpiX = dx,
                    DpiY = dy,
                    Scale = Math.Round(dx / 96.0, 4)
                });
            }
            return true;
        }, IntPtr.Zero);
        list.Sort((a, b) => a.X != b.X ? a.X.CompareTo(b.X) : a.Y.CompareTo(b.Y));
        return list;
    }

    public class WinItem {
        public long Hwnd;
        public uint Pid;
        public string ClassName;
        public string Title;
        public int Left, Top, Right, Bottom;
        public string MonitorDevice;
    }

    public static List<WinItem> GetChromeWindows(HashSet<uint> pidFilter) {
        var list = new List<WinItem>();
        EnumWindows(delegate(IntPtr hWnd, IntPtr lParam) {
            if (!IsWindowVisible(hWnd)) return true;
            uint pid;
            GetWindowThreadProcessId(hWnd, out pid);
            if (pidFilter != null && pidFilter.Count > 0 && !pidFilter.Contains(pid)) return true;
            var cls = new StringBuilder(128);
            GetClassName(hWnd, cls, cls.Capacity);
            if (cls.ToString() != "Chrome_WidgetWin_1") return true;
            var ttl = new StringBuilder(512);
            GetWindowText(hWnd, ttl, ttl.Capacity);
            RECT rc;
            GetWindowRect(hWnd, out rc);
            if ((rc.Right - rc.Left) < 100 || (rc.Bottom - rc.Top) < 100) return true;
            string monDev = "";
            IntPtr hMon = MonitorFromWindow(hWnd, 2);
            if (hMon != IntPtr.Zero) {
                var mi = new MONITORINFOEX();
                mi.cbSize = (uint)Marshal.SizeOf(typeof(MONITORINFOEX));
                if (GetMonitorInfo(hMon, ref mi)) monDev = mi.szDevice;
            }
            list.Add(new WinItem {
                Hwnd = hWnd.ToInt64(),
                Pid = pid,
                ClassName = cls.ToString(),
                Title = ttl.ToString(),
                Left = rc.Left,
                Top = rc.Top,
                Right = rc.Right,
                Bottom = rc.Bottom,
                MonitorDevice = monDev
            });
            return true;
        }, IntPtr.Zero);
        return list;
    }
}
"@
    }
    return [AutoscreenWin32]::GetMonitors()
}

function Seed-DebugProfile {
    param(
        [string]$SrcUserData,
        [string]$DstUserData,
        [string]$ProfileDir,
        [bool]$ForceResync
    )
    $dstProfile = Join-Path $DstUserData $ProfileDir
    $alreadySeeded = (Test-Path -LiteralPath (Join-Path $DstUserData "Local State")) -and (Test-Path -LiteralPath (Join-Path $dstProfile "Preferences"))
    $result = [ordered]@{
        seeded         = $false
        already_seeded = $alreadySeeded
        resynced       = $false
        cookies_copied = $false
        warnings       = @()
    }
    if ($alreadySeeded -and -not $ForceResync) {
        $result.cookies_copied = Test-Path -LiteralPath (Join-Path $dstProfile "Network\Cookies")
        return $result
    }
    New-Item -ItemType Directory -Force -Path $DstUserData | Out-Null
    New-Item -ItemType Directory -Force -Path $dstProfile | Out-Null

    $srcLS = Join-Path $SrcUserData "Local State"
    if (Test-Path -LiteralPath $srcLS) {
        Copy-Item -LiteralPath $srcLS -Destination (Join-Path $DstUserData "Local State") -Force
    }
    $srcFirstRun = Join-Path $SrcUserData "First Run"
    if (Test-Path -LiteralPath $srcFirstRun) {
        Copy-Item -LiteralPath $srcFirstRun -Destination (Join-Path $DstUserData "First Run") -Force -ErrorAction SilentlyContinue
    }

    $srcProfile = Join-Path $SrcUserData $ProfileDir
    if (-not (Test-Path -LiteralPath $srcProfile)) {
        throw "Source Chrome profile directory not found: $srcProfile"
    }

    $excludeDirs = @(
        "Cache", "Code Cache", "GPUCache", "GrShaderCache",
        "GraphiteDawnCache", "DawnCache", "DawnGraphiteCache", "DawnWebGPUCache",
        "Service Worker", "OptimizationGuide", "ComponentCRX", "Crashpad"
    )
    $roboArgs = @(
        $srcProfile, $dstProfile,
        "/E", "/R:0", "/W:0", "/NFL", "/NDL", "/NJH", "/NJS", "/NP", "/NC", "/NS",
        "/XF", "LOCK", "SingletonLock", "SingletonCookie", "SingletonSocket",
        "/XD"
    ) + $excludeDirs
    $null = & robocopy.exe @roboArgs 2>&1
    # robocopy exit codes 0-7 are success/partial-success; >=8 indicates some skipped/locked files
    if ($LASTEXITCODE -ge 8) {
        $result.warnings += "Some files (such as Cookies) were locked by an active Chrome instance and skipped during copy (robocopy exit $LASTEXITCODE)."
    }
    $result.seeded = $true
    $result.resynced = $ForceResync
    $result.cookies_copied = Test-Path -LiteralPath (Join-Path $dstProfile "Network\Cookies")
    return $result
}

function Invoke-CdpCommand {
    param(
        [System.Net.WebSockets.ClientWebSocket]$Socket,
        [int]$Id,
        [string]$Method,
        [hashtable]$Params = @{}
    )
    $payload = @{
        id     = $Id
        method = $Method
        params = $Params
    } | ConvertTo-Json -Depth 10 -Compress
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($payload)
    $seg = New-Object System.ArraySegment[byte] -ArgumentList (, $bytes)
    $cts = New-Object System.Threading.CancellationTokenSource(10000)
    $Socket.SendAsync($seg, [System.Net.WebSockets.WebSocketMessageType]::Text, $true, $cts.Token).GetAwaiter().GetResult()

    $buf = New-Object byte[] 65536
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        $ms = New-Object System.IO.MemoryStream
        do {
            $rseg = New-Object System.ArraySegment[byte] -ArgumentList (, $buf)
            $rcts = New-Object System.Threading.CancellationTokenSource(5000)
            $res = $Socket.ReceiveAsync($rseg, $rcts.Token).GetAwaiter().GetResult()
            if ($res.Count -gt 0) {
                $ms.Write($buf, 0, $res.Count)
            }
        } while (-not $res.EndOfMessage)
        $msgText = [System.Text.Encoding]::UTF8.GetString($ms.ToArray())
        $ms.Dispose()
        if (-not $msgText) { continue }
        $obj = $msgText | ConvertFrom-Json
        if ($null -ne $obj.id -and [int]$obj.id -eq $Id) {
            if ($null -ne $obj.error) {
                throw "CDP $Method failed: $($obj.error | ConvertTo-Json -Compress)"
            }
            return $obj.result
        }
    }
    throw "Timed out waiting for CDP response to $Method (id=$Id)"
}

function Get-CdpVersion {
    param([int]$Port)
    try {
        return Invoke-RestMethod -Uri "http://127.0.0.1:$Port/json/version" -TimeoutSec 2
    } catch {
        return $null
    }
}

function Get-CdpTargets {
    param([int]$Port)
    try {
        $res = Invoke-RestMethod -Uri "http://127.0.0.1:$Port/json/list" -TimeoutSec 2
        if ($null -eq $res) { return @() }
        return @($res)
    } catch {
        return @()
    }
}

function Get-DebugChromePids {
    param([string]$TargetUserDataDir)
    $clean = [System.IO.Path]::GetFullPath($TargetUserDataDir).TrimEnd('\').ToLowerInvariant()
    $pids = New-Object 'System.Collections.Generic.HashSet[uint32]'
    $procs = Get-CimInstance Win32_Process -Filter "name = 'chrome.exe'" -ErrorAction SilentlyContinue
    foreach ($p in $procs) {
        if ($p.CommandLine -and $p.CommandLine.ToLowerInvariant().Contains($clean) -and -not $p.CommandLine.Contains("--type=")) {
            [void]$pids.Add([uint32]$p.ProcessId)
        }
    }
    return ,$pids
}

function Invoke-ViaInteractiveTask {
    param(
        [string]$TaskName,
        [string]$ScriptPath,
        [string]$OutReceiptPath
    )
    $stateDir = Split-Path -Parent $OutReceiptPath
    New-Item -ItemType Directory -Force -Path $stateDir | Out-Null
    if (Test-Path -LiteralPath $OutReceiptPath) {
        Remove-Item -LiteralPath $OutReceiptPath -Force -ErrorAction SilentlyContinue
    }

    $argParts = @(
        "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden",
        "-File", "`"$ScriptPath`""
    )
    if ($Account) { $argParts += @("-Account", "`"$Account`"") }
    if ($Profile) { $argParts += @("-Profile", "`"$Profile`"") }
    if ($SourceUserDataDir) { $argParts += @("-SourceUserDataDir", "`"$SourceUserDataDir`"") }
    if ($UserDataDir) { $argParts += @("-UserDataDir", "`"$UserDataDir`"") }
    $argParts += @("-DebugPort", "$DebugPort")
    if ($Url) { $argParts += @("-Url", "`"$Url`"") }
    if ($Fullscreen) { $argParts += "-Fullscreen" } else { $argParts += "-Fullscreen:`$false" }
    if ($Inspect) { $argParts += "-Inspect" }
    if ($ResyncProfile) { $argParts += "-ResyncProfile" }
    if ($CloseExisting) { $argParts += "-CloseExisting" }
    $argParts += @("-ReceiptPath", "`"$OutReceiptPath`"")

    $argLine = $argParts -join " "
    $userId = "$env:COMPUTERNAME\$env:USERNAME"
    $xmlEscapedArgs = [System.Security.SecurityElement]::Escape($argLine)
    $xmlEscapedUser = [System.Security.SecurityElement]::Escape($userId)
    $xmlBody = @"
<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Autoscreen Chrome multi-monitor CDP launcher</Description>
  </RegistrationInfo>
  <Triggers />
  <Principals>
    <Principal id="Author">
      <UserId>$xmlEscapedUser</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <ExecutionTimeLimit>PT5M</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>powershell.exe</Command>
      <Arguments>$xmlEscapedArgs</Arguments>
    </Exec>
  </Actions>
</Task>
"@
    $xmlPath = Join-Path $stateDir "chrome-displays-task.xml"
    [System.IO.File]::WriteAllText($xmlPath, $xmlBody, [System.Text.Encoding]::Unicode)
    try {
        $createOut = & schtasks.exe /Create /TN $TaskName /XML $xmlPath /F 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw "schtasks /Create failed: $($createOut -join ' ')"
        }
        $runOut = & schtasks.exe /Run /TN $TaskName 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw "schtasks /Run failed: $($runOut -join ' ')"
        }
        $deadline = (Get-Date).AddSeconds(35)
        while ((Get-Date) -lt $deadline) {
            if (Test-Path -LiteralPath $OutReceiptPath) {
                Start-Sleep -Milliseconds 250
                $raw = Get-Content -LiteralPath $OutReceiptPath -Raw -Encoding UTF8 -ErrorAction SilentlyContinue
                if ($raw -and $raw.Trim().StartsWith("{")) {
                    return $raw
                }
            }
            Start-Sleep -Milliseconds 300
        }
        throw "Timed out waiting for interactive task '$TaskName' receipt at $OutReceiptPath"
    } finally {
        Remove-Item -LiteralPath $xmlPath -Force -ErrorAction SilentlyContinue
    }
}

try {
    $chromeExe = Find-ChromeExe
    $resolvedSource = [System.IO.Path]::GetFullPath($SourceUserDataDir)
    $resolvedDest = [System.IO.Path]::GetFullPath($UserDataDir)
    if ($DebugPort -gt 0 -and ($resolvedSource.TrimEnd('\').ToLowerInvariant() -eq $resolvedDest.TrimEnd('\').ToLowerInvariant())) {
        throw "Chrome 136+ ignores --remote-debugging-port on the default User Data directory. Specify a separate -UserDataDir (default: DebugUserData)."
    }

    $profileDir = Resolve-ChromeProfile -DataDir $resolvedSource -AccountEmail $Account -ExplicitProfile $Profile
    $monitors = Get-MonitorList
    if ($monitors.Count -eq 0) {
        throw "No physical display monitors detected."
    }

    $inspectIndex = $monitors.Count - 1
    for ($i = 0; $i -lt $monitors.Count; $i++) {
        if ($monitors[$i].Primary) { $inspectIndex = $i; break }
    }

    if ($DryRun) {
        $plan = [ordered]@{
            command             = "chrome-debug-displays.ps1"
            dry_run             = $true
            chrome              = $chromeExe
            account             = $Account
            profile_dir         = $profileDir
            source_user_data_dir = $resolvedSource
            user_data_dir       = $resolvedDest
            debug_port          = $DebugPort
            url                 = $Url
            fullscreen          = [bool]$Fullscreen
            inspect             = [bool]$Inspect
            resync_profile      = [bool]$ResyncProfile
            close_existing      = [bool]$CloseExisting
            interactive_task    = $InteractiveTask
            current_desktop     = [AutoscreenWin32]::CurrentDesktopName()
            monitors            = @($monitors | ForEach-Object {
                [ordered]@{
                    device  = $_.Device
                    primary = $_.Primary
                    x       = $_.X
                    y       = $_.Y
                    width   = $_.Width
                    height  = $_.Height
                    dpi     = $_.DpiX
                    scale   = $_.Scale
                }
            })
        }
        $json = $plan | ConvertTo-Json -Depth 8
        Write-Output $json
        exit 0
    }

    # If caller requested an interactive scheduled task (or we are not on Default desktop and -InteractiveTask was supplied), delegate now
    $curDesktop = [AutoscreenWin32]::CurrentDesktopName()
    if ($InteractiveTask -and $InteractiveTask.Trim() -ne "" -and $curDesktop -ne "Default") {
        $rp = if ($ReceiptPath) { $ReceiptPath } else { Join-Path $env:LOCALAPPDATA "Autoscreen\chrome-displays-receipt.json" }
        $rawReceipt = Invoke-ViaInteractiveTask -TaskName $InteractiveTask.Trim() -ScriptPath $PSCommandPath -OutReceiptPath $rp
        Write-Output $rawReceipt
        exit 0
    }

    if ($CloseExisting) {
        $existingPids = Get-DebugChromePids -TargetUserDataDir $resolvedDest
        foreach ($epid in $existingPids) {
            Stop-Process -Id $epid -Force -ErrorAction SilentlyContinue
        }
        if ($existingPids.Count -gt 0) {
            Start-Sleep -Milliseconds 1200
        }
    }

    $seedInfo = $null
    if ($DebugPort -gt 0) {
        $seedInfo = Seed-DebugProfile -SrcUserData $resolvedSource -DstUserData $resolvedDest -ProfileDir $profileDir -ForceResync ([bool]$ResyncProfile)
    }

    # Launch Chrome in debug mode if CDP isn't already running on $DebugPort
    $cdpVer = if ($DebugPort -gt 0) { Get-CdpVersion -Port $DebugPort } else { $null }
    $launchedPid = 0
    $firstUrl = if ($Inspect -and $inspectIndex -eq 0) { "chrome://inspect/#remote-debugging" } else { $Url }

    if ($null -eq $cdpVer) {
        $m0 = $monitors[0]
        $chromeArgs = @(
            "--user-data-dir=`"$resolvedDest`"",
            "--profile-directory=`"$profileDir`"",
            "--no-first-run",
            "--no-default-browser-check",
            "--new-window",
            "--window-position=$($m0.X),$($m0.Y)",
            "--window-size=$($m0.Width),$($m0.Height)"
        )
        if ($DebugPort -gt 0) {
            $chromeArgs += "--remote-debugging-port=$DebugPort"
            $chromeArgs += "--remote-allow-origins=*"
        }
        $chromeArgs += $firstUrl
        $proc = Start-Process -FilePath $chromeExe -ArgumentList ($chromeArgs -join " ") -PassThru
        $launchedPid = $proc.Id

        if ($DebugPort -gt 0) {
            $deadline = (Get-Date).AddSeconds(15)
            while ((Get-Date) -lt $deadline) {
                $cdpVer = Get-CdpVersion -Port $DebugPort
                if ($null -ne $cdpVer -and $cdpVer.webSocketDebuggerUrl) {
                    break
                }
                Start-Sleep -Milliseconds 250
            }
            if ($null -eq $cdpVer -or -not $cdpVer.webSocketDebuggerUrl) {
                throw "Chrome started (PID $launchedPid) but CDP did not become reachable on http://127.0.0.1:$DebugPort/json/version within 15s."
            }
        }
    }

    # Wait briefly for Chrome's initial page target to appear
    Start-Sleep -Milliseconds 800

    $ws = New-Object System.Net.WebSockets.ClientWebSocket
    $cts = New-Object System.Threading.CancellationTokenSource(10000)
    $ws.ConnectAsync([Uri]$cdpVer.webSocketDebuggerUrl, $cts.Token).GetAwaiter().GetResult()
    $cmdId = 1

    try {
        # Discover existing page targets and group by windowId
        $targetsRes = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Target.getTargets"
        $pageTargets = @($targetsRes.targetInfos | Where-Object { $_.type -eq "page" })

        $windowEntries = @()
        $seenWinIds = @{}
        foreach ($pt in $pageTargets) {
            try {
                $wInfo = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.getWindowForTarget" -Params @{ targetId = $pt.targetId }
                $wid = [int]$wInfo.windowId
                if (-not $seenWinIds.ContainsKey($wid)) {
                    $seenWinIds[$wid] = $true
                    $windowEntries += [PSCustomObject]@{
                        WindowId = $wid
                        TargetId = [string]$pt.targetId
                        Url      = [string]$pt.url
                    }
                }
            } catch {}
        }

        # Create additional browser windows so we have one window per monitor
        for ($i = $windowEntries.Count; $i -lt $monitors.Count; $i++) {
            $tUrl = if ($Inspect -and $i -eq $inspectIndex) { "chrome://inspect/#remote-debugging" } else { $Url }
            $created = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Target.createTarget" -Params @{
                url       = $tUrl
                newWindow = $true
            }
            $tid = [string]$created.targetId
            Start-Sleep -Milliseconds 300
            $wInfo = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.getWindowForTarget" -Params @{ targetId = $tid }
            $wid = [int]$wInfo.windowId
            $seenWinIds[$wid] = $true
            $windowEntries += [PSCustomObject]@{
                WindowId = $wid
                TargetId = $tid
                Url      = $tUrl
            }
        }

        # Assign each window to its corresponding monitor using Win32 physical positioning + CDP fullscreen
        $debugPids = New-Object 'System.Collections.Generic.HashSet[uint32]'
        foreach ($dp in (Get-DebugChromePids -TargetUserDataDir $resolvedDest)) {
            [void]$debugPids.Add([uint32]$dp)
        }
        if ($launchedPid -gt 0) { [void]$debugPids.Add([uint32]$launchedPid) }

        # First normalize all windows via CDP so SetWindowPos can freely move them across monitors
        for ($i = 0; $i -lt $monitors.Count; $i++) {
            $we = $windowEntries[$i]
            try {
                $null = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.setWindowBounds" -Params @{
                    windowId = $we.WindowId
                    bounds   = @{ windowState = "normal" }
                }
            } catch {}
        }
        Start-Sleep -Milliseconds 300

        # Map each windowId to its Win32 HWND by giving each window a temporary unique size or matching current Chrome HWNDs
        $hwnds = [AutoscreenWin32]::GetChromeWindows($debugPids)
        # If pidFilter matched 0 (e.g. reused existing Chrome process whose command line differed), query by CDP window count
        if ($hwnds.Count -lt $monitors.Count) {
            # Fallback: use CDP DIP bounds directly
            $useCdpMove = $true
        } else {
            $useCdpMove = $false
        }

        # To pair exact windowId -> HWND reliably, probe each windowId by setting a distinct temporary height (610 + i*10) via CDP
        # Wait: even simpler & cleaner - use CDP Browser.setWindowBounds in DIPs, THEN if Win32 sees any window on the wrong monitor,
        # move its HWND to the exact physical monitor rect with SetWindowPos and re-apply CDP fullscreen!
        $winResults = @()
        for ($i = 0; $i -lt $monitors.Count; $i++) {
            $m = $monitors[$i]
            $we = $windowEntries[$i]

            # Calculate Chrome DIP coordinates: find primary-anchored DIP rect using System.Windows.Forms logical coordinates
            # Or compute approximate DIP target; then refine with Win32 SetWindowPos using exact physical coordinates!
            $dipLeft = [int][math]::Round($m.X / $m.Scale)
            $dipTop = [int][math]::Round($m.Y / $m.Scale)
            $dipW = [int][math]::Round($m.Width / $m.Scale)
            $dipH = [int][math]::Round($m.Height / $m.Scale)

            # Set a unique probe width/height briefly so we can identify the exact HWND for this windowId
            $probeW = 720 + ($i * 37)
            $probeH = 520 + ($i * 29)
            $null = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.setWindowBounds" -Params @{
                windowId = $we.WindowId
                bounds   = @{
                    left        = $dipLeft + 40
                    top         = $dipTop + 40
                    width       = $probeW
                    height      = $probeH
                    windowState = "normal"
                }
            }
            Start-Sleep -Milliseconds 250

            # Read back CDP bounds & locate exact Win32 HWND matching this window
            $curWins = [AutoscreenWin32]::GetChromeWindows($debugPids)
            $matchedHwnd = [IntPtr]::Zero
            $bestDiff = [int]::MaxValue
            foreach ($cw in $curWins) {
                $wPx = $cw.Right - $cw.Left
                $hPx = $cw.Bottom - $cw.Top
                $expW = [int][math]::Round($probeW * $m.Scale)
                $expH = [int][math]::Round($probeH * $m.Scale)
                $diff = [math]::Abs($wPx - $expW) + [math]::Abs($hPx - $expH)
                if ($diff -lt $bestDiff) {
                    $bestDiff = $diff
                    $matchedHwnd = [IntPtr]$cw.Hwnd
                }
            }
            if ($matchedHwnd -ne [IntPtr]::Zero) {
                # Move window onto the exact physical target monitor (centered inset first so Windows updates its monitor DPI)
                $insetX = $m.X + 80
                $insetY = $m.Y + 80
                $insetW = [math]::Max(800, $m.Width - 160)
                $insetH = [math]::Max(600, $m.Height - 160)
                [AutoscreenWin32]::ShowWindow($matchedHwnd, 9) | Out-Null
                [AutoscreenWin32]::SetWindowPos($matchedHwnd, [IntPtr]::Zero, $insetX, $insetY, $insetW, $insetH, 0x0044) | Out-Null
                Start-Sleep -Milliseconds 200
                # Second SetWindowPos after DPI change settles
                [AutoscreenWin32]::SetWindowPos($matchedHwnd, [IntPtr]::Zero, $m.X, $m.Y, $m.Width, $m.Height, 0x0044) | Out-Null
                Start-Sleep -Milliseconds 200
            } else {
                $null = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.setWindowBounds" -Params @{
                    windowId = $we.WindowId
                    bounds   = @{
                        left        = $dipLeft
                        top         = $dipTop
                        width       = $dipW
                        height      = $dipH
                        windowState = "normal"
                    }
                }
                Start-Sleep -Milliseconds 250
            }

            if ($Fullscreen) {
                $null = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.setWindowBounds" -Params @{
                    windowId = $we.WindowId
                    bounds   = @{ windowState = "fullscreen" }
                }
                Start-Sleep -Milliseconds 250
            }

            $finalBounds = Invoke-CdpCommand -Socket $ws -Id ($cmdId++) -Method "Browser.getWindowBounds" -Params @{ windowId = $we.WindowId }
            $verifiedDevice = ""
            $physRect = $null
            if ($matchedHwnd -ne [IntPtr]::Zero) {
                $rc = New-Object AutoscreenWin32+RECT
                if ([AutoscreenWin32]::GetWindowRect($matchedHwnd, [ref]$rc)) {
                    $physRect = [ordered]@{
                        left   = $rc.Left
                        top    = $rc.Top
                        width  = ($rc.Right - $rc.Left)
                        height = ($rc.Bottom - $rc.Top)
                    }
                }
                $hMon = [AutoscreenWin32]::MonitorFromWindow($matchedHwnd, 2)
                if ($hMon -ne [IntPtr]::Zero) {
                    $mi = New-Object AutoscreenWin32+MONITORINFOEX
                    $mi.cbSize = [uint32][System.Runtime.InteropServices.Marshal]::SizeOf([type][AutoscreenWin32+MONITORINFOEX])
                    if ([AutoscreenWin32]::GetMonitorInfo($hMon, [ref]$mi)) {
                        $verifiedDevice = $mi.szDevice
                    }
                }
            }

            $winResults += [ordered]@{
                monitor          = [ordered]@{
                    device  = $m.Device
                    primary = $m.Primary
                    x       = $m.X
                    y       = $m.Y
                    width   = $m.Width
                    height  = $m.Height
                    dpi     = $m.DpiX
                }
                target_id        = $we.TargetId
                window_id        = $we.WindowId
                hwnd             = $matchedHwnd.ToInt64()
                url              = $we.Url
                window_state     = $finalBounds.bounds.windowState
                cdp_bounds       = $finalBounds.bounds
                physical_rect    = $physRect
                verified_monitor = $verifiedDevice
                on_target_monitor = ($verifiedDevice -eq $m.Device)
            }
        }
    } finally {
        if ($ws.State -eq [System.Net.WebSockets.WebSocketState]::Open) {
            try {
                $closeCts = New-Object System.Threading.CancellationTokenSource(2000)
                $ws.CloseAsync([System.Net.WebSockets.WebSocketCloseStatus]::NormalClosure, "done", $closeCts.Token).GetAwaiter().GetResult()
            } catch {}
        }
        $ws.Dispose()
    }

    $outputObj = [ordered]@{
        command              = "chrome-debug-displays.ps1"
        ok                   = $true
        chrome               = $chromeExe
        desktop              = [AutoscreenWin32]::CurrentDesktopName()
        account              = $Account
        profile_dir          = $profileDir
        source_user_data_dir = $resolvedSource
        user_data_dir        = $resolvedDest
        seed                 = $seedInfo
        launched_pid         = $launchedPid
        cdp                  = [ordered]@{
            port        = $DebugPort
            version_url = "http://127.0.0.1:$DebugPort/json/version"
            list_url    = "http://127.0.0.1:$DebugPort/json/list"
            browser     = $cdpVer.Browser
            ws_url      = $cdpVer.webSocketDebuggerUrl
            reachable   = $true
        }
        fullscreen           = [bool]$Fullscreen
        monitors_count       = $monitors.Count
        windows              = $winResults
    }

    $jsonOut = $outputObj | ConvertTo-Json -Depth 10
    if ($ReceiptPath) {
        $rDir = Split-Path -Parent $ReceiptPath
        if ($rDir) { New-Item -ItemType Directory -Force -Path $rDir | Out-Null }
        [System.IO.File]::WriteAllText($ReceiptPath, $jsonOut, (New-Object System.Text.UTF8Encoding($false)))
    }
    Write-Output $jsonOut
} catch {
    $errObj = [ordered]@{
        command = "chrome-debug-displays.ps1"
        ok      = $false
        error   = $_.Exception.Message
        detail  = $_.ScriptStackTrace
    }
    $errJson = $errObj | ConvertTo-Json -Depth 6
    if ($ReceiptPath) {
        $rDir = Split-Path -Parent $ReceiptPath
        if ($rDir) { New-Item -ItemType Directory -Force -Path $rDir | Out-Null }
        [System.IO.File]::WriteAllText($ReceiptPath, $errJson, (New-Object System.Text.UTF8Encoding($false)))
    }
    Write-Output $errJson
    exit 1
}
