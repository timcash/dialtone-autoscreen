//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func enumeratePhysicalMonitors() ([]MonitorInfo, error) {
	if runtime.GOOS == "darwin" {
		// Query CoreGraphics display bounds via python-free Swift/system_profiler fallback or single default.
		return []MonitorInfo{{Index: 1, DeviceName: "MainDisplay", Primary: true, X: 0, Y: 0, Width: 1920, Height: 1080}}, nil
	}
	return nil, fmt.Errorf("local physical monitor enumeration requires Windows or macOS (host is %s); pass --node legion-metal", runtime.GOOS)
}

func ensureKioskLocal(spec *KioskSpec, _ string, _ bool) (map[string]any, error) {
	if runtime.GOOS == "darwin" {
		chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		if _, err := os.Stat(chrome); err != nil {
			return nil, fmt.Errorf("Google Chrome not found at %s", chrome)
		}
		mon := MonitorInfo{Index: 1, DeviceName: "MainDisplay", Primary: true, X: 0, Y: 0, Width: 1920, Height: 1080}
		cmd := exec.Command(chrome, buildKioskBrowserArgs(spec, mon)...)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		spec.PID = cmd.Process.Pid
		spec.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
		return map[string]any{
			"ok":      true,
			"name":    spec.Name,
			"url":     spec.URL,
			"action":  "launched",
			"pid":     cmd.Process.Pid,
			"monitor": mon,
		}, nil
	}
	return nil, fmt.Errorf("local kiosk launch requires Windows or macOS (host is %s); pass --node legion-metal", runtime.GOOS)
}

func installKioskDaemonLocal(spec *KioskSpec) (map[string]any, error) {
	dtBin, err := managedDialtoneBin()
	if err != nil {
		dtBin = "dialtone"
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		label := "com.dialtone.autoscreen.kiosk." + spec.Name
		plistPath := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array>
    <string>%s</string><string>autoscreen</string><string>kiosk</string><string>ensure</string><string>--name</string><string>%s</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StartInterval</key><integer>%d</integer>
</dict></plist>
`, label, dtBin, spec.Name, spec.IntervalSec)
		_ = os.MkdirAll(filepath.Dir(plistPath), 0o755)
		if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "platform": "darwin", "plist": plistPath, "interval_sec": spec.IntervalSec}, nil
	}
	// Linux systemd user unit + timer
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	_ = os.MkdirAll(unitDir, 0o755)
	svcPath := filepath.Join(unitDir, "dialtone-kiosk-"+spec.Name+".service")
	tmrPath := filepath.Join(unitDir, "dialtone-kiosk-"+spec.Name+".timer")
	svc := fmt.Sprintf("[Unit]\nDescription=Dialtone Autoscreen Kiosk (%s)\n\n[Service]\nType=oneshot\nExecStart=%s autoscreen kiosk ensure --name %s\n", spec.Name, dtBin, spec.Name)
	tmr := fmt.Sprintf("[Unit]\nDescription=Dialtone Autoscreen Kiosk Timer (%s)\n\n[Timer]\nOnBootSec=20s\nOnUnitActiveSec=%ds\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n", spec.Name, spec.IntervalSec)
	if err := os.WriteFile(svcPath, []byte(svc), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(tmrPath, []byte(tmr), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "platform": "linux", "service": svcPath, "timer": tmrPath, "interval_sec": spec.IntervalSec}, nil
}

func inspectKioskStatusLocal(spec *KioskSpec, monitors []MonitorInfo) map[string]any {
	return map[string]any{
		"name":             spec.Name,
		"url":              spec.URL,
		"monitor_index":    spec.MonitorIndex,
		"monitor_device":   spec.MonitorDevice,
		"interval_sec":     spec.IntervalSec,
		"auto_start":       spec.AutoStartOnBoot,
		"task_name":        spec.TaskName,
		"monitors_seen":    len(monitors),
		"last_checked_at":  spec.LastCheckedAt,
		"last_http_status": spec.LastHTTPStatus,
	}
}

func captureMonitorScreenshotLocal(_ int, _, _ string) (MonitorInfo, int64, error) {
	return MonitorInfo{}, 0, fmt.Errorf("local monitor screenshot requires Windows (host is %s); pass --node legion-metal", runtime.GOOS)
}

func stopKioskLocal(spec *KioskSpec, uninstall bool) (map[string]any, error) {
	home, _ := os.UserHomeDir()
	removed := false
	if uninstall {
		if runtime.GOOS == "darwin" {
			p := filepath.Join(home, "Library", "LaunchAgents", "com.dialtone.autoscreen.kiosk."+spec.Name+".plist")
			if os.Remove(p) == nil {
				removed = true
			}
		} else {
			base := filepath.Join(home, ".config", "systemd", "user", "dialtone-kiosk-"+spec.Name)
			if os.Remove(base+".service") == nil || os.Remove(base+".timer") == nil {
				removed = true
			}
		}
	}
	_ = strings.TrimSpace(spec.Name)
	return map[string]any{"ok": true, "name": spec.Name, "removed_daemon": removed}, nil
}
