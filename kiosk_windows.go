//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	reCmdDebugPort   = regexp.MustCompile(`--remote-debugging-port=(\d+)`)
	reCmdUserDataDir = regexp.MustCompile(`--user-data-dir=(?:"([^"]+)"|([^\s]+))`)
	reCmdHTTPURL     = regexp.MustCompile(`https?://[^\s"'<>]+`)
)

func findWindowsKioskBrowser() (string, error) {
	if p, err := findWindowsChromeExe(); err == nil {
		return p, nil
	}
	candidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "Edge", "Application", "msedge.exe"),
	}
	for _, p := range candidates {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", errors.New("neither Google Chrome nor Microsoft Edge found on Windows")
}

func runPSJSON(script string, out any) (string, error) {
	fullScript := "$ProgressPreference = 'SilentlyContinue'\n" + script
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePSUTF16LE(fullScript))
	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	txt := strings.TrimSpace(stdoutBuf.String())
	errTxt := strings.TrimSpace(stderrBuf.String())
	if err != nil {
		return txt, fmt.Errorf("powershell failed: %w (stdout=%s stderr=%s)", err, txt, errTxt)
	}
	payload := extractJSONPayload(txt)
	if out != nil && payload != "" {
		if err := json.Unmarshal([]byte(payload), out); err != nil {
			return txt, fmt.Errorf("decode powershell json: %w (raw=%s)", err, txt)
		}
	}
	return payload, nil
}

func enumeratePhysicalMonitors() ([]MonitorInfo, error) {
	ps := `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
$items = @()
foreach ($s in [System.Windows.Forms.Screen]::AllScreens) {
  $items += [pscustomobject]@{
    device_name = $s.DeviceName
    primary     = [bool]$s.Primary
    x           = [int]$s.Bounds.X
    y           = [int]$s.Bounds.Y
    width       = [int]$s.Bounds.Width
    height      = [int]$s.Bounds.Height
  }
}
ConvertTo-Json -InputObject @($items) -Compress
`
	var list []MonitorInfo
	if _, err := runPSJSON(ps, &list); err != nil {
		return nil, err
	}
	return sortMonitorsLeftToRight(list), nil
}

func minimizeSuppressedAppsLocal(patterns []string) ([]MinimizedWindowInfo, error) {
	if len(patterns) == 0 {
		return []MinimizedWindowInfo{}, nil
	}
	ps := buildWindowsMinimizeAppsPS(patterns)
	var minimized []MinimizedWindowInfo
	if _, err := runPSJSON(ps, &minimized); err != nil {
		return nil, err
	}
	if minimized == nil {
		minimized = []MinimizedWindowInfo{}
	}
	return minimized, nil
}

func ensureKioskLocal(spec *KioskSpec, closeLegacyProfile string, forceRestart bool) (map[string]any, error) {
	monitors, err := enumeratePhysicalMonitors()
	if err != nil {
		return nil, err
	}
	mon, err := selectMonitor(monitors, spec.MonitorIndex, spec.MonitorDevice)
	if err != nil {
		return nil, err
	}
	spec.MonitorIndex = mon.Index
	spec.MonitorDevice = mon.DeviceName

	browserPath, err := findWindowsKioskBrowser()
	if err != nil {
		return nil, err
	}
	spec.BrowserPath = browserPath
	if err := os.MkdirAll(spec.ProfileDir, 0o755); err != nil {
		return nil, err
	}

	args := buildKioskBrowserArgs(spec, mon)
	argsJSON, _ := json.Marshal(args)
	forceStr := "$false"
	if forceRestart {
		forceStr = "$true"
	}

	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type @"
using System;
using System.Runtime.InteropServices;
public struct KRECT { public int Left; public int Top; public int Right; public int Bottom; }
public class KioskWin {
  [DllImport("user32.dll")] public static extern bool MoveWindow(IntPtr hWnd, int X, int Y, int nWidth, int nHeight, bool bRepaint);
  [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr hWnd, int nCmdShow);
  [DllImport("user32.dll")] public static extern bool IsIconic(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr hWnd, IntPtr hWndInsertAfter, int X, int Y, int cx, int cy, uint uFlags);
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hWnd, out KRECT lpRect);
}
"@

$profileDir = %s
$legacyProfile = %s
$browserExe = %s
$browserArgs = ConvertFrom-Json %s
$monX = %d; $monY = %d; $monW = %d; $monH = %d
$forceRestart = %s

if ($legacyProfile -ne '') {
  Get-CimInstance Win32_Process | Where-Object {
    $_.Name -match '^(chrome|msedge)\.exe$' -and $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($legacyProfile.ToLowerInvariant())
  } | ForEach-Object {
    Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
  }
}

$profLower = $profileDir.ToLowerInvariant()
$existing = @(Get-CimInstance Win32_Process | Where-Object {
  $_.Name -match '^(chrome|msedge)\.exe$' -and $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($profLower)
})

$alivePid = 0
$repositioned = $false
if (-not $forceRestart -and $existing.Count -gt 0) {
  foreach ($ep in $existing) {
    $gp = Get-Process -Id $ep.ProcessId -ErrorAction SilentlyContinue
    if ($gp -and $gp.MainWindowHandle -ne 0) {
      $alivePid = $gp.Id
      $hwnd = $gp.MainWindowHandle
      $isMin = [KioskWin]::IsIconic($hwnd)
      $rc = New-Object KRECT
      $boundsOk = $false
      if (-not $isMin -and [KioskWin]::GetWindowRect($hwnd, [ref]$rc)) {
        if ([Math]::Abs($rc.Left - $monX) -le 32 -and [Math]::Abs($rc.Top - $monY) -le 32 -and ($rc.Right - $rc.Left) -ge ($monW - 64) -and ($rc.Bottom - $rc.Top) -ge ($monH - 64)) {
          $boundsOk = $true
        }
      }
      if (-not $boundsOk) {
        if ($isMin) { [KioskWin]::ShowWindow($hwnd, 9) | Out-Null }
        [KioskWin]::MoveWindow($hwnd, $monX, $monY, $monW, $monH, $true) | Out-Null
        [KioskWin]::ShowWindow($hwnd, 3) | Out-Null
        [KioskWin]::SetWindowPos($hwnd, [IntPtr]::Zero, $monX, $monY, $monW, $monH, 0x0010 -bor 0x0040) | Out-Null
        $repositioned = $true
      }
      break
    }
  }
}

$action = 'healthy'
if ($repositioned) { $action = 'repositioned' }
if ($forceRestart -or $alivePid -eq 0) {
  foreach ($ep in $existing) {
    Stop-Process -Id $ep.ProcessId -Force -ErrorAction SilentlyContinue
  }
  Start-Sleep -Milliseconds 600
  $proc = Start-Process -FilePath $browserExe -ArgumentList $browserArgs -PassThru
  $alivePid = $proc.Id
  $action = 'launched'
  $deadline = (Get-Date).AddSeconds(12)
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Milliseconds 400
    $wins = @(Get-CimInstance Win32_Process | Where-Object {
      $_.Name -match '^(chrome|msedge)\.exe$' -and $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($profLower)
    })
    $positioned = $false
    foreach ($w in $wins) {
      $gp = Get-Process -Id $w.ProcessId -ErrorAction SilentlyContinue
      if ($gp -and $gp.MainWindowHandle -ne 0) {
        $alivePid = $gp.Id
        [KioskWin]::MoveWindow($gp.MainWindowHandle, $monX, $monY, $monW, $monH, $true) | Out-Null
        [KioskWin]::SetForegroundWindow($gp.MainWindowHandle) | Out-Null
        Start-Sleep -Milliseconds 1500
        [KioskWin]::MoveWindow($gp.MainWindowHandle, $monX, $monY, $monW, $monH, $true) | Out-Null
        $positioned = $true
        break
      }
    }
    if ($positioned) { break }
  }
  Start-Sleep -Seconds 2
}

[pscustomobject]@{
  ok      = $true
  action  = $action
  pid     = $alivePid
  monitor = $monX
} | ConvertTo-Json -Compress
`, psQuote(spec.ProfileDir), psQuote(closeLegacyProfile), psQuote(browserPath), psQuote(string(argsJSON)),
		mon.X, mon.Y, mon.Width, mon.Height, forceStr)

	var psRes struct {
		OK     bool   `json:"ok"`
		Action string `json:"action"`
		PID    int    `json:"pid"`
	}
	if _, err := runPSJSON(ps, &psRes); err != nil {
		return nil, err
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	spec.PID = psRes.PID
	spec.LastCheckedAt = nowStr
	if psRes.Action == "launched" {
		spec.LastRestartedAt = nowStr
	}

	cdpInfo, _ := ensureKioskURLAndFullscreen(spec)
	if nav, ok := cdpInfo["navigated"].(bool); ok && nav && psRes.Action == "healthy" {
		psRes.Action = "navigated"
	} else if fsRestored, ok := cdpInfo["restored_fullscreen"].(bool); ok && fsRestored && psRes.Action == "healthy" {
		psRes.Action = "restored_fullscreen"
	}

	httpCode, probeErr := probeKioskURL(spec.URL)
	spec.LastHTTPStatus = httpCode
	if probeErr != nil {
		spec.LastError = probeErr.Error()
	} else {
		spec.LastError = ""
	}

	out := map[string]any{
		"ok":          true,
		"name":        spec.Name,
		"url":         spec.URL,
		"action":      psRes.Action,
		"pid":         psRes.PID,
		"browser":     browserPath,
		"monitor":     mon,
		"interval_s":  spec.IntervalSec,
		"debug_port":  spec.DebugPort,
		"http_status": httpCode,
		"http_error":  spec.LastError,
		"checked_at":  nowStr,
	}
	for k, v := range cdpInfo {
		out[k] = v
	}
	return out, nil
}

func captureOpenBrowsersLocal() ([]CapturedBrowserWindow, []MonitorInfo, error) {
	monitors, err := enumeratePhysicalMonitors()
	if err != nil {
		return nil, nil, err
	}
	ps := `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type @"
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text;
public class BrowserEnumWin {
  public delegate bool EnumWindowsProc(IntPtr hWnd, IntPtr lParam);
  [DllImport("user32.dll")] public static extern bool EnumWindows(EnumWindowsProc lpEnumFunc, IntPtr lParam);
  [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern bool IsIconic(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern int GetWindowText(IntPtr hWnd, StringBuilder lpString, int nMaxCount);
  [DllImport("user32.dll")] public static extern int GetWindowTextLength(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr hWnd, out uint lpdwProcessId);
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hWnd, out BRECT lpRect);
  public struct BRECT { public int Left; public int Top; public int Right; public int Bottom; }

  public static List<long[]> Collect() {
    var list = new List<long[]>();
    EnumWindows((hWnd, lParam) => {
      if (!IsWindowVisible(hWnd) || IsIconic(hWnd)) return true;
      BRECT r;
      if (!GetWindowRect(hWnd, out r)) return true;
      int w = r.Right - r.Left;
      int h = r.Bottom - r.Top;
      if (w < 200 || h < 200) return true;
      uint pid = 0;
      GetWindowThreadProcessId(hWnd, out pid);
      list.Add(new long[] { hWnd.ToInt64(), (long)pid, r.Left, r.Top, w, h });
      return true;
    }, IntPtr.Zero);
    return list;
  }

  public static string ReadTitle(IntPtr hWnd) {
    int len = GetWindowTextLength(hWnd);
    if (len <= 0) return "";
    var sb = new StringBuilder(len + 1);
    GetWindowText(hWnd, sb, sb.Capacity);
    return sb.ToString();
  }
}
"@

$cmdMap = @{}
$nameMap = @{}
foreach ($p in (Get-CimInstance Win32_Process | Where-Object { $_.Name -match '^(chrome|msedge)\.exe$' })) {
  $cmdMap[[int]$p.ProcessId] = [string]$p.CommandLine
  $nameMap[[int]$p.ProcessId] = [string]$p.Name
}

$items = @()
foreach ($row in [BrowserEnumWin]::Collect()) {
  $hwndLong = $row[0]
  $pidVal = [int]$row[1]
  if (-not $nameMap.ContainsKey($pidVal)) { continue }
  $title = [BrowserEnumWin]::ReadTitle([IntPtr]$hwndLong)
  $url = ''
  try {
    $el = [System.Windows.Automation.AutomationElement]::FromHandle([IntPtr]$hwndLong)
    if ($el) {
      $cond = New-Object System.Windows.Automation.PropertyCondition(
        [System.Windows.Automation.AutomationElement]::ControlTypeProperty,
        [System.Windows.Automation.ControlType]::Edit
      )
      $edits = $el.FindAll([System.Windows.Automation.TreeScope]::Descendants, $cond)
      foreach ($ed in $edits) {
        $nm = [string]$ed.Current.Name
        if ($nm -match 'Address|search bar|URL') {
          $vp = $null
          if ($ed.TryGetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern, [ref]$vp)) {
            $cand = ([string]$vp.Current.Value).Trim()
            if ($cand -ne '') { $url = $cand; break }
          }
        }
      }
    }
  } catch {}
  $items += [pscustomobject]@{
    pid          = $pidVal
    process      = $nameMap[$pidVal]
    title        = $title
    url          = $url
    command_line = $cmdMap[$pidVal]
    left         = [int]$row[2]
    top          = [int]$row[3]
    width        = [int]$row[4]
    height       = [int]$row[5]
  }
}
ConvertTo-Json -InputObject @($items) -Compress
`
	var raw []struct {
		PID         int    `json:"pid"`
		Process     string `json:"process"`
		Title       string `json:"title"`
		URL         string `json:"url"`
		CommandLine string `json:"command_line"`
		Left        int    `json:"left"`
		Top         int    `json:"top"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
	}
	if _, err := runPSJSON(ps, &raw); err != nil {
		return nil, monitors, err
	}

	bestByMonitor := map[int]CapturedBrowserWindow{}
	for _, r := range raw {
		mon, merr := matchWindowToMonitor(r.Left, r.Top, r.Width, r.Height, monitors)
		if merr != nil {
			continue
		}
		var debugPort int
		if m := reCmdDebugPort.FindStringSubmatch(r.CommandLine); len(m) == 2 {
			debugPort, _ = strconv.Atoi(m[1])
		}
		var userDataDir string
		if m := reCmdUserDataDir.FindStringSubmatch(r.CommandLine); len(m) == 3 {
			if m[1] != "" {
				userDataDir = m[1]
			} else {
				userDataDir = m[2]
			}
		}
		foundURL := strings.TrimSpace(r.URL)
		if debugPort > 0 {
			if tabs, terr := cdpListTabs(debugPort); terr == nil && len(tabs) > 0 && strings.TrimSpace(tabs[0].URL) != "" {
				foundURL = strings.TrimSpace(tabs[0].URL)
			}
		}
		if foundURL == "" {
			if u := reCmdHTTPURL.FindString(r.CommandLine); u != "" {
				foundURL = u
			}
		} else if !strings.Contains(foundURL, "://") && strings.Contains(foundURL, ".") {
			foundURL = "https://" + foundURL
		}

		isFS := absInt(r.Left-mon.X) <= 16 && absInt(r.Top-mon.Y) <= 16 && r.Width >= mon.Width-16 && r.Height >= mon.Height-16
		cand := CapturedBrowserWindow{
			PID:           r.PID,
			Process:       r.Process,
			Title:         r.Title,
			URL:           foundURL,
			UserDataDir:   userDataDir,
			DebugPort:     debugPort,
			Monitor:       mon,
			Left:          r.Left,
			Top:           r.Top,
			Width:         r.Width,
			Height:        r.Height,
			IsFullscreen:  isFS,
			SuggestedName: fmt.Sprintf("monitor-%d", mon.Index),
		}
		if prev, exists := bestByMonitor[mon.Index]; !exists || (cand.Width*cand.Height) > (prev.Width*prev.Height) {
			bestByMonitor[mon.Index] = cand
		}
	}

	out := make([]CapturedBrowserWindow, 0, len(bestByMonitor))
	for _, b := range bestByMonitor {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Monitor.Index < out[j].Monitor.Index })
	return out, monitors, nil
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func buildWindowsKioskInstallPS(spec *KioskSpec, dtExe, cmdWrapper, user string) string {
	intervalMin := spec.IntervalSec / 60
	if intervalMin < 1 {
		intervalMin = 1
	}
	conhostArgs := fmt.Sprintf(`--headless cmd.exe /c "%s"`, cmdWrapper)
	return strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		fmt.Sprintf("$action = New-ScheduledTaskAction -Execute 'conhost.exe' -Argument %s", psQuote(conhostArgs)),
		fmt.Sprintf("$trigBoot = New-ScheduledTaskTrigger -AtLogOn -User %s", psQuote(user)),
		"$trigBoot.Delay = 'PT20S'",
		fmt.Sprintf("$trigWatch = New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval (New-TimeSpan -Minutes %d)", intervalMin),
		fmt.Sprintf("$principal = New-ScheduledTaskPrincipal -UserId %s -LogonType Interactive", psQuote(user)),
		"$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances IgnoreNew -ExecutionTimeLimit (New-TimeSpan -Minutes 5)",
		fmt.Sprintf("Register-ScheduledTask -TaskName %s -Action $action -Trigger @($trigBoot, $trigWatch) -Principal $principal -Settings $settings -Description %s -Force | Out-Null",
			psQuote(spec.TaskName),
			psQuote(fmt.Sprintf("Dialtone Autoscreen Kiosk (%s -> monitor %d, auto-start on restart + every %dm watchdog)", spec.Name, spec.MonitorIndex, intervalMin)),
		),
		fmt.Sprintf("[pscustomobject]@{ ok=$true; task_name=%s; interval_min=%d; auto_start_on_boot=$true; wrapper=%s; dialtone_bin=%s } | ConvertTo-Json -Compress",
			psQuote(spec.TaskName), intervalMin, psQuote(cmdWrapper), psQuote(dtExe)),
	}, "\n")
}

func installKioskDaemonLocal(spec *KioskSpec) (map[string]any, error) {
	dtExe, err := managedDialtoneBin()
	if err != nil {
		home, _ := os.UserHomeDir()
		dtExe = filepath.Join(home, ".dialtone", "bin", "dialtone.exe")
	}
	if err := os.MkdirAll(autoscreenKioskDir(), 0o755); err != nil {
		return nil, err
	}
	wrapperPath := filepath.Join(autoscreenKioskDir(), spec.Name+"-watchdog.cmd")
	wrapperBody := fmt.Sprintf("@echo off\r\n\"%s\" autoscreen kiosk ensure --name \"%s\"\r\n", dtExe, spec.Name)
	if err := os.WriteFile(wrapperPath, []byte(wrapperBody), 0o644); err != nil {
		return nil, err
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		user = "timca"
	}
	ps := buildWindowsKioskInstallPS(spec, dtExe, wrapperPath, user)
	var out map[string]any
	if _, err := runPSJSON(ps, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func installKioskWallDaemonLocal(cfg *KioskWallConfig) (map[string]any, error) {
	dtExe, err := managedDialtoneBin()
	if err != nil {
		home, _ := os.UserHomeDir()
		dtExe = filepath.Join(home, ".dialtone", "bin", "dialtone.exe")
	}
	if err := os.MkdirAll(autoscreenKioskDir(), 0o755); err != nil {
		return nil, err
	}
	wrapperPath := filepath.Join(autoscreenKioskDir(), "wall-watchdog.cmd")
	wrapperBody := fmt.Sprintf("@echo off\r\n\"%s\" autoscreen kiosk watch --all\r\n", dtExe)
	if err := os.WriteFile(wrapperPath, []byte(wrapperBody), 0o644); err != nil {
		return nil, err
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		user = "timca"
	}
	ps := buildWindowsWallInstallPS(cfg, dtExe, wrapperPath, user)
	var out map[string]any
	if _, err := runPSJSON(ps, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func stopKioskWallDaemonLocal(cfg *KioskWallConfig, uninstall bool) (map[string]any, error) {
	taskName := defaultKioskWallTaskName
	if cfg != nil && cfg.TaskName != "" {
		taskName = cfg.TaskName
	}
	uninstStr := "$false"
	if uninstall {
		uninstStr = "$true"
	}
	ps := fmt.Sprintf(`
$stopped = 0
try { Stop-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue } catch {}
Get-CimInstance Win32_Process | Where-Object {
  $_.CommandLine -and $_.CommandLine -match 'kiosk\s+(watch|wall)' -and $_.CommandLine -match '--all|wall-watchdog\.cmd'
} | ForEach-Object {
  Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
  $stopped++
}
$removed = $false
if (%s) {
  try {
    Unregister-ScheduledTask -TaskName %s -Confirm:$false -ErrorAction Stop
    $removed = $true
  } catch {}
}
[pscustomobject]@{ ok=$true; task_name=%s; stopped=$stopped; removed_task=$removed } | ConvertTo-Json -Compress
`, psQuote(taskName), uninstStr, psQuote(taskName), psQuote(taskName))
	var out map[string]any
	if _, err := runPSJSON(ps, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func inspectKioskWallStatusLocal(cfg *KioskWallConfig) map[string]any {
	if cfg == nil {
		cfg = defaultWallConfig()
	}
	ps := fmt.Sprintf(`
$taskState = 'not_installed'
try {
  $t = Get-ScheduledTask -TaskName %s -ErrorAction Stop
  $taskState = [string]$t.State
} catch {}
[pscustomobject]@{ task_state = $taskState } | ConvertTo-Json -Compress
`, psQuote(cfg.TaskName))
	var live struct {
		TaskState string `json:"task_state"`
	}
	_, _ = runPSJSON(ps, &live)
	return map[string]any{
		"task_name":        cfg.TaskName,
		"task_state":       live.TaskState,
		"interval_sec":     cfg.IntervalSec,
		"ensure_every_sec": cfg.EnsureEverySec,
		"minimize_apps":    cfg.MinimizeApps,
		"auto_start":       cfg.AutoStartOnBoot,
		"updated_at":       cfg.UpdatedAt,
	}
}

func inspectKioskStatusLocal(spec *KioskSpec, monitors []MonitorInfo) map[string]any {
	ps := fmt.Sprintf(`
$profLower = %s.ToLowerInvariant()
$procs = @(Get-CimInstance Win32_Process | Where-Object { $_.Name -match '^(chrome|msedge)\.exe$' -and $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($profLower) })
$running = $procs.Count -gt 0
$pids = @($procs | ForEach-Object { [int]$_.ProcessId })
$taskState = 'not_installed'
try {
  $t = Get-ScheduledTask -TaskName %s -ErrorAction Stop
  $taskState = [string]$t.State
} catch {}
[pscustomobject]@{
  running    = $running
  pids       = $pids
  task_state = $taskState
} | ConvertTo-Json -Compress
`, psQuote(spec.ProfileDir), psQuote(spec.TaskName))
	var live struct {
		Running   bool   `json:"running"`
		PIDs      []int  `json:"pids"`
		TaskState string `json:"task_state"`
	}
	_, _ = runPSJSON(ps, &live)
	mon, _ := selectMonitor(monitors, spec.MonitorIndex, spec.MonitorDevice)
	return map[string]any{
		"name":              spec.Name,
		"url":               spec.URL,
		"monitor":           mon,
		"interval_sec":      spec.IntervalSec,
		"debug_port":        spec.DebugPort,
		"enforce_url":       spec.EnforceURL,
		"minimize_apps":     spec.MinimizeApps,
		"auto_start":        spec.AutoStartOnBoot,
		"task_name":         spec.TaskName,
		"task_state":        live.TaskState,
		"running":           live.Running,
		"pids":              live.PIDs,
		"last_checked_at":   spec.LastCheckedAt,
		"last_restarted":    spec.LastRestartedAt,
		"last_observed_url": spec.LastObservedURL,
		"last_http_status":  spec.LastHTTPStatus,
		"last_error":        spec.LastError,
	}
}

func captureMonitorScreenshotLocal(monitorIdx int, monitorDev, outPath string) (MonitorInfo, int64, error) {
	monitors, err := enumeratePhysicalMonitors()
	if err != nil {
		return MonitorInfo{}, 0, err
	}
	mon, err := selectMonitor(monitors, monitorIdx, monitorDev)
	if err != nil {
		return MonitorInfo{}, 0, err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return mon, 0, err
	}
	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Drawing
$bmp = New-Object System.Drawing.Bitmap(%d, %d)
$g = [System.Drawing.Graphics]::FromImage($bmp)
$g.CopyFromScreen(%d, %d, 0, 0, $bmp.Size)
$bmp.Save(%s, [System.Drawing.Imaging.ImageFormat]::Png)
$g.Dispose()
$bmp.Dispose()
[pscustomobject]@{ ok=$true; bytes=(Get-Item %s).Length } | ConvertTo-Json -Compress
`, mon.Width, mon.Height, mon.X, mon.Y, psQuote(outPath), psQuote(outPath))
	var res struct {
		Bytes int64 `json:"bytes"`
	}
	if _, err := runPSJSON(ps, &res); err != nil {
		return mon, 0, err
	}
	return mon, res.Bytes, nil
}

func stopKioskLocal(spec *KioskSpec, uninstall bool) (map[string]any, error) {
	uninstStr := "$false"
	if uninstall {
		uninstStr = "$true"
	}
	ps := fmt.Sprintf(`
$profLower = %s.ToLowerInvariant()
$stopped = 0
Get-CimInstance Win32_Process | Where-Object {
  $_.Name -match '^(chrome|msedge)\.exe$' -and $_.CommandLine -and $_.CommandLine.ToLowerInvariant().Contains($profLower)
} | ForEach-Object {
  Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
  $stopped++
}
$removedTask = $false
if (%s) {
  try {
    Unregister-ScheduledTask -TaskName %s -Confirm:$false -ErrorAction Stop
    $removedTask = $true
  } catch {}
}
[pscustomobject]@{ ok=$true; stopped=$stopped; removed_task=$removedTask } | ConvertTo-Json -Compress
`, psQuote(spec.ProfileDir), uninstStr, psQuote(spec.TaskName))
	var out map[string]any
	if _, err := runPSJSON(ps, &out); err != nil {
		return nil, err
	}
	out["name"] = spec.Name
	return out, nil
}
