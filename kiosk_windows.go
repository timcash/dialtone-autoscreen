//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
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
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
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
$onTarget = $false
if (-not $forceRestart -and $existing.Count -gt 0) {
  foreach ($ep in $existing) {
    $gp = Get-Process -Id $ep.ProcessId -ErrorAction SilentlyContinue
    if ($gp -and $gp.MainWindowHandle -ne 0) {
      $alivePid = $gp.Id
      $rc = New-Object KRECT
      if ([KioskWin]::GetWindowRect($gp.MainWindowHandle, [ref]$rc)) {
        if ([Math]::Abs($rc.Left - $monX) -le 32 -and [Math]::Abs($rc.Top - $monY) -le 32 -and ($rc.Right - $rc.Left) -ge ($monW - 64)) {
          $onTarget = $true
        } else {
          [KioskWin]::MoveWindow($gp.MainWindowHandle, $monX, $monY, $monW, $monH, $true) | Out-Null
          [KioskWin]::ShowWindow($gp.MainWindowHandle, 3) | Out-Null
          $onTarget = $true
        }
      }
      break
    }
  }
}

$action = 'healthy'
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
	httpCode, probeErr := probeKioskURL(spec.URL)
	spec.LastHTTPStatus = httpCode
	if probeErr != nil {
		spec.LastError = probeErr.Error()
	} else {
		spec.LastError = ""
	}

	return map[string]any{
		"ok":          true,
		"name":        spec.Name,
		"url":         spec.URL,
		"action":      psRes.Action,
		"pid":         psRes.PID,
		"browser":     browserPath,
		"monitor":     mon,
		"interval_s":  spec.IntervalSec,
		"http_status": httpCode,
		"http_error":  spec.LastError,
		"checked_at":  nowStr,
	}, nil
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
		"name":             spec.Name,
		"url":              spec.URL,
		"monitor":          mon,
		"interval_sec":     spec.IntervalSec,
		"auto_start":       spec.AutoStartOnBoot,
		"task_name":        spec.TaskName,
		"task_state":       live.TaskState,
		"running":          live.Running,
		"pids":             live.PIDs,
		"last_checked_at":  spec.LastCheckedAt,
		"last_restarted":   spec.LastRestartedAt,
		"last_http_status": spec.LastHTTPStatus,
		"last_error":       spec.LastError,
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
