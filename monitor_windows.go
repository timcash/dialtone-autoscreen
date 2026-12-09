//go:build windows

package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

//go:embed scripts/chrome-debug-displays.ps1
var chromeDebugDisplaysPS1 string

var (
	winUser32  = syscall.NewLazyDLL("user32.dll")
	procEnumW  = winUser32.NewProc("EnumWindows")
	procIsVis  = winUser32.NewProc("IsWindowVisible")
	procGetTxt = winUser32.NewProc("GetWindowTextW")
	procGetCls = winUser32.NewProc("GetClassNameW")
	procGetPID = winUser32.NewProc("GetWindowThreadProcessId")
	procGetRct = winUser32.NewProc("GetWindowRect")
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

type windowEntry struct {
	HWND   uint64 `json:"hwnd"`
	PID    uint32 `json:"pid"`
	Title  string `json:"title"`
	Class  string `json:"class"`
	X      int32  `json:"x"`
	Y      int32  `json:"y"`
	Width  int32  `json:"width"`
	Height int32  `json:"height"`
}

func listDesktopWindows(filterPID uint32) ([]windowEntry, error) {
	var out []windowEntry
	cb := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
		vis, _, _ := procIsVis.Call(hwnd)
		if vis == 0 {
			return 1
		}
		var pid uint32
		_, _, _ = procGetPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if filterPID != 0 && pid != filterPID {
			return 1
		}
		titleBuf := make([]uint16, 256)
		n, _, _ := procGetTxt.Call(hwnd, uintptr(unsafe.Pointer(&titleBuf[0])), uintptr(len(titleBuf)))
		title := syscall.UTF16ToString(titleBuf[:n])
		clsBuf := make([]uint16, 128)
		cn, _, _ := procGetCls.Call(hwnd, uintptr(unsafe.Pointer(&clsBuf[0])), uintptr(len(clsBuf)))
		cls := syscall.UTF16ToString(clsBuf[:cn])
		var rc winRect
		_, _, _ = procGetRct.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
		if strings.TrimSpace(title) == "" && filterPID == 0 {
			return 1
		}
		out = append(out, windowEntry{
			HWND:   uint64(hwnd),
			PID:    pid,
			Title:  title,
			Class:  cls,
			X:      rc.Left,
			Y:      rc.Top,
			Width:  rc.Right - rc.Left,
			Height: rc.Bottom - rc.Top,
		})
		return 1
	})
	_, _, _ = procEnumW.Call(cb, 0)
	return out, nil
}

func findWindowsChromeExe() (string, error) {
	candidates := []string{
		filepath.Join(os.Getenv("ProgramFiles"), "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Google", "Chrome", "Application", "chrome.exe"),
	}
	for _, p := range candidates {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", errors.New("Google Chrome executable not found in standard Windows locations")
}

func defaultChromeProfileDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dialtone", "chrome-debug-profile")
}

func encodePSUTF16LE(script string) string {
	u16 := utf16.Encode([]rune(script))
	b := make([]byte, len(u16)*2)
	for i, v := range u16 {
		b[i*2] = byte(v)
		b[i*2+1] = byte(v >> 8)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ensureMonitorBrowser starts debug Chrome on the logged-in console user's physical
// monitor (Session 1) using an Interactive Windows Scheduled Task if DevTools on
// 127.0.0.1:<port> is not already answering.
func ensureMonitorBrowser(port int, targetURL, profileDir, taskName string) (map[string]any, error) {
	if port <= 0 {
		port = defaultCDPPort
	}
	if targetURL == "" {
		targetURL = defaultMonitorURL
	}
	if profileDir == "" {
		profileDir = defaultChromeProfileDir()
	}
	if taskName == "" {
		taskName = "Autoscreen-Monitor"
	}

	if ver, err := cdpGetVersion(port); err == nil {
		return map[string]any{
			"ok":              true,
			"already_running": true,
			"browser":         ver.Browser,
			"port":            port,
			"url":             targetURL,
			"profile_dir":     profileDir,
		}, nil
	}

	chromeExe, err := findWindowsChromeExe()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	user := os.Getenv("USERNAME")
	if user == "" {
		user = "corner"
	}

	chromeArgLine := fmt.Sprintf(
		`--remote-debugging-port=%d --remote-debugging-address=127.0.0.1 --user-data-dir="%s" --no-first-run --no-default-browser-check --start-maximized --new-window "%s"`,
		port, profileDir, targetURL,
	)
	ps := strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		fmt.Sprintf("$action = New-ScheduledTaskAction -Execute %s -Argument %s", psQuote(chromeExe), psQuote(chromeArgLine)),
		fmt.Sprintf("$principal = New-ScheduledTaskPrincipal -UserId %s -LogonType Interactive", psQuote(user)),
		"$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -ExecutionTimeLimit (New-TimeSpan -Hours 0)",
		fmt.Sprintf("Register-ScheduledTask -TaskName %s -Action $action -Principal $principal -Settings $settings -Description 'Autoscreen physical monitor Chrome (DevTools 127.0.0.1)' -Force | Out-Null", psQuote(taskName)),
		fmt.Sprintf("Start-ScheduledTask -TaskName %s", psQuote(taskName)),
	}, "\n")

	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePSUTF16LE(ps))
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("failed to start interactive monitor task %s: %v (%s)", taskName, err, strings.TrimSpace(string(out)))
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ver, err := cdpGetVersion(port); err == nil {
			return map[string]any{
				"ok":              true,
				"already_running": false,
				"started_task":    taskName,
				"browser":         ver.Browser,
				"port":            port,
				"url":             targetURL,
				"profile_dir":     profileDir,
			}, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return nil, fmt.Errorf("monitor task %s started Chrome, but DevTools did not answer on 127.0.0.1:%d within 15s", taskName, port)
}

type displaysOptions struct {
	Account       string
	Profile       string
	UserDataDir   string
	DebugPort     int
	URL           string
	Fullscreen    bool
	Inspect       bool
	ResyncProfile bool
	CloseExisting bool
	TaskName      string
	DryRun        bool
}

func runChromeDisplaysLocal(opts displaysOptions) (map[string]any, error) {
	tmpDir, err := os.MkdirTemp("", "dialtone-autoscreen-displays-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	scriptPath := filepath.Join(tmpDir, "chrome-debug-displays.ps1")
	if err := os.WriteFile(scriptPath, []byte(chromeDebugDisplaysPS1), 0o644); err != nil {
		return nil, err
	}
	psArgs := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath}
	if opts.Account != "" {
		psArgs = append(psArgs, "-Account", opts.Account)
	}
	if opts.Profile != "" {
		psArgs = append(psArgs, "-Profile", opts.Profile)
	}
	if opts.UserDataDir != "" {
		psArgs = append(psArgs, "-UserDataDir", opts.UserDataDir)
	}
	if opts.DebugPort > 0 {
		psArgs = append(psArgs, "-DebugPort", strconv.Itoa(opts.DebugPort))
	}
	if opts.URL != "" {
		psArgs = append(psArgs, "-Url", opts.URL)
	}
	if opts.Fullscreen {
		psArgs = append(psArgs, "-Fullscreen")
	} else {
		psArgs = append(psArgs, "-Fullscreen:$false")
	}
	if opts.Inspect {
		psArgs = append(psArgs, "-Inspect")
	}
	if opts.ResyncProfile {
		psArgs = append(psArgs, "-ResyncProfile")
	}
	if opts.CloseExisting {
		psArgs = append(psArgs, "-CloseExisting")
	}
	if opts.TaskName != "" {
		psArgs = append(psArgs, "-InteractiveTask", opts.TaskName)
	}
	if opts.DryRun {
		psArgs = append(psArgs, "-DryRun")
	}
	cmd := exec.Command("powershell.exe", psArgs...)
	raw, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(raw))
	var parsed map[string]any
	if err == nil && json.Unmarshal([]byte(text), &parsed) == nil {
		return parsed, nil
	}
	if err != nil {
		return nil, fmt.Errorf("chrome displays failed: %v (%s)", err, text)
	}
	return map[string]any{"ok": true, "output": text}, nil
}
