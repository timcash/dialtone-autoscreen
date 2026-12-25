package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const defaultKioskWallTaskName = "DialtoneAutoscreenWall"

// DefaultFusionSuppressApps are the default Windows process and window-title
// substrings kept minimized so Autodesk Fusion never steals focus or covers kiosks.
var DefaultFusionSuppressApps = []string{
	"Fusion360",
	"Autodesk Fusion",
	"AdskIdentityManager",
	"FusionLauncher",
	"AcCefSubprocess",
}

// protectedProcessNames are never minimized even if a window title contains a
// suppressed app keyword (for example, a browser tab titled "Autodesk Fusion").
var protectedProcessNames = map[string]bool{
	"chrome":          true,
	"msedge":          true,
	"firefox":         true,
	"brave":           true,
	"explorer":        true,
	"dialtone":        true,
	"antigravity":     true,
	"code":            true,
	"powershell":      true,
	"pwsh":            true,
	"conhost":         true,
	"cmd":             true,
	"windowsterminal": true,
	"svchost":         true,
	"dwm":             true,
	"csrss":           true,
}

// MonitorInfo describes one physical display ordered left-to-right (Index 1 = leftmost).
type MonitorInfo struct {
	Index      int    `json:"index"`
	DeviceName string `json:"device_name"`
	Primary    bool   `json:"primary"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
}

// KioskSpec persists desired kiosk monitor placement, CDP URL enforcement,
// auto-restart, and watchdog policy.
type KioskSpec struct {
	Name            string   `json:"name"`
	URL             string   `json:"url"`
	MonitorIndex    int      `json:"monitor_index"`
	MonitorDevice   string   `json:"monitor_device,omitempty"`
	IntervalSec     int      `json:"interval_sec"`
	AutoStartOnBoot bool     `json:"auto_start_on_boot"`
	ProfileDir      string   `json:"profile_dir"`
	TaskName        string   `json:"task_name"`
	BrowserPath     string   `json:"browser_path,omitempty"`
	DebugPort       int      `json:"debug_port,omitempty"`
	EnforceURL      bool     `json:"enforce_url,omitempty"`
	MinimizeApps    []string `json:"minimize_apps,omitempty"`
	PID             int      `json:"pid,omitempty"`
	LastCheckedAt   string   `json:"last_checked_at,omitempty"`
	LastRestartedAt string   `json:"last_restarted_at,omitempty"`
	LastHTTPStatus  int      `json:"last_http_status,omitempty"`
	LastObservedURL string   `json:"last_observed_url,omitempty"`
	LastError       string   `json:"last_error,omitempty"`
	UpdatedAt       string   `json:"updated_at"`
}

// KioskWallConfig persists the multi-monitor kiosk wall and background app
// suppression watchdog configuration (~/.dialtone/autoscreen/wall.json).
type KioskWallConfig struct {
	IntervalSec     int      `json:"interval_sec"`
	EnsureEverySec  int      `json:"ensure_every_sec"`
	MinimizeApps    []string `json:"minimize_apps"`
	AutoStartOnBoot bool     `json:"auto_start_on_boot"`
	TaskName        string   `json:"task_name"`
	UpdatedAt       string   `json:"updated_at"`
}

// MinimizedWindowInfo records one window minimized by the suppressor pass.
type MinimizedWindowInfo struct {
	PID     int    `json:"pid"`
	Process string `json:"process"`
	Title   string `json:"title"`
	HWND    int64  `json:"hwnd"`
}

// CapturedBrowserWindow describes one live browser window discovered on a monitor.
type CapturedBrowserWindow struct {
	PID           int         `json:"pid"`
	Process       string      `json:"process"`
	Title         string      `json:"title"`
	URL           string      `json:"url"`
	UserDataDir   string      `json:"user_data_dir,omitempty"`
	DebugPort     int         `json:"debug_port,omitempty"`
	Monitor       MonitorInfo `json:"monitor"`
	Left          int         `json:"left"`
	Top           int         `json:"top"`
	Width         int         `json:"width"`
	Height        int         `json:"height"`
	IsFullscreen  bool        `json:"is_fullscreen"`
	SuggestedName string      `json:"suggested_name"`
}

// sortMonitorsLeftToRight deterministically sorts monitors by Bounds.X ascending
// (tie-breaking by Y, then DeviceName) and assigns 1-based left-to-right indices.
func sortMonitorsLeftToRight(in []MonitorInfo) []MonitorInfo {
	out := append([]MonitorInfo(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].X != out[j].X {
			return out[i].X < out[j].X
		}
		if out[i].Y != out[j].Y {
			return out[i].Y < out[j].Y
		}
		return out[i].DeviceName < out[j].DeviceName
	})
	for i := range out {
		out[i].Index = i + 1
	}
	return out
}

// selectMonitor chooses a monitor by explicit device name or 1-based left-to-right index.
func selectMonitor(monitors []MonitorInfo, index int, device string) (MonitorInfo, error) {
	sorted := sortMonitorsLeftToRight(monitors)
	if len(sorted) == 0 {
		return MonitorInfo{}, errors.New("no physical monitors detected")
	}
	if dev := strings.TrimSpace(device); dev != "" {
		for _, m := range sorted {
			if strings.EqualFold(m.DeviceName, dev) {
				return m, nil
			}
		}
		return MonitorInfo{}, fmt.Errorf("monitor device %q not found (%d displays detected)", dev, len(sorted))
	}
	if index <= 0 {
		index = 1
	}
	if index > len(sorted) {
		return MonitorInfo{}, fmt.Errorf("monitor index %d out of range (only %d physical monitors detected)", index, len(sorted))
	}
	return sorted[index-1], nil
}

// matchWindowToMonitor assigns a window rectangle to the physical monitor containing
// its center point (falling back to nearest monitor center).
func matchWindowToMonitor(left, top, width, height int, monitors []MonitorInfo) (MonitorInfo, error) {
	sorted := sortMonitorsLeftToRight(monitors)
	if len(sorted) == 0 {
		return MonitorInfo{}, errors.New("no physical monitors detected")
	}
	cx := left + width/2
	cy := top + height/2
	for _, m := range sorted {
		if cx >= m.X && cx < m.X+m.Width && cy >= m.Y && cy < m.Y+m.Height {
			return m, nil
		}
	}
	best := sorted[0]
	bestDist := int64(1<<62 - 1)
	for _, m := range sorted {
		mx := int64(m.X + m.Width/2)
		my := int64(m.Y + m.Height/2)
		dx := int64(cx) - mx
		dy := int64(cy) - my
		d := dx*dx + dy*dy
		if d < bestDist {
			bestDist = d
			best = m
		}
	}
	return best, nil
}

func sanitizeKioskName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "default"
	}
	return out
}

func defaultKioskDebugPort(monitorIndex int) int {
	if monitorIndex < 1 {
		monitorIndex = 1
	}
	if monitorIndex > 99 {
		monitorIndex = 99
	}
	return 9300 + monitorIndex
}

func parseCSVApps(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		key := strings.ToLower(p)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	return out
}

func mergeAppLists(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, item := range list {
			p := strings.TrimSpace(item)
			if p == "" {
				continue
			}
			key := strings.ToLower(p)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, p)
		}
	}
	return out
}

// shouldSuppressWindow returns true if a visible window matches any suppression
// pattern and is not a protected browser or system/agent process.
func shouldSuppressWindow(procName, title string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	proc := strings.ToLower(strings.TrimSpace(procName))
	proc = strings.TrimSuffix(proc, ".exe")
	if protectedProcessNames[proc] {
		return false
	}
	titleLow := strings.ToLower(strings.TrimSpace(title))
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		patNoExe := strings.TrimSuffix(pat, ".exe")
		if proc != "" && (strings.Contains(proc, patNoExe) || proc == patNoExe) {
			return true
		}
		if titleLow != "" && strings.Contains(titleLow, pat) {
			return true
		}
	}
	return false
}

// normalizeKioskURL normalizes scheme, host, and trailing path slash for URL
// drift comparison while preserving exact paths and query parameters.
func normalizeKioskURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.ToLower(s), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = "/"
	}
	norm := scheme + "://" + host + path
	if u.RawQuery != "" {
		norm += "?" + u.RawQuery
	}
	return norm
}

// kioskURLMatches checks whether the active browser tab is still on the expected
// kiosk URL (rejecting blank, error, newtab, or navigated-away pages).
func kioskURLMatches(currentURL, expectedURL string) bool {
	cur := strings.TrimSpace(currentURL)
	exp := strings.TrimSpace(expectedURL)
	if cur == "" || exp == "" {
		return false
	}
	curLow := strings.ToLower(cur)
	if curLow == "about:blank" ||
		strings.HasPrefix(curLow, "chrome://") ||
		strings.HasPrefix(curLow, "chrome-error://") ||
		strings.HasPrefix(curLow, "edge://") {
		return false
	}
	return normalizeKioskURL(cur) == normalizeKioskURL(exp)
}

// isAuthFlowURL returns true when a kiosk tab is on a sign-in or OAuth page
// so the 30s URL watchdog does not interrupt an interactive login flow.
func isAuthFlowURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	if host == "accounts.google.com" ||
		host == "login.microsoftonline.com" ||
		strings.HasSuffix(host, ".cloudflareaccess.com") ||
		(host == "github.com" && strings.HasPrefix(path, "/login")) {
		return true
	}
	return strings.HasPrefix(path, "/login") ||
		strings.HasPrefix(path, "/signin") ||
		strings.HasPrefix(path, "/sign-in") ||
		strings.HasPrefix(path, "/auth/") ||
		strings.HasPrefix(path, "/oauth")
}

// ensureKioskURLAndFullscreen inspects the kiosk browser's localhost CDP port,
// navigates back to spec.URL if the tab drifted, and enforces fullscreen state.
func ensureKioskURLAndFullscreen(spec *KioskSpec) (map[string]any, error) {
	if spec == nil || spec.DebugPort <= 0 {
		return map[string]any{"cdp_checked": false}, nil
	}
	tabs, err := cdpListTabs(spec.DebugPort)
	if err != nil {
		return map[string]any{
			"cdp_checked": false,
			"debug_port":  spec.DebugPort,
			"cdp_error":   err.Error(),
		}, err
	}
	if len(tabs) == 0 {
		return map[string]any{
			"cdp_checked": true,
			"debug_port":  spec.DebugPort,
			"tab_count":   0,
		}, errors.New("no open Chrome page tabs on kiosk debug port")
	}

	// Prefer a tab already matching spec.URL, else inspect the primary tab.
	targetTab := tabs[0]
	for _, t := range tabs {
		if kioskURLMatches(t.URL, spec.URL) {
			targetTab = t
			break
		}
	}
	spec.LastObservedURL = targetTab.URL
	matches := kioskURLMatches(targetTab.URL, spec.URL)
	authFlow := !matches && isAuthFlowURL(targetTab.URL)

	navigated := false
	restoredFullscreen := false
	windowState := ""
	if targetTab.WebSocketDebuggerURL != "" {
		conn, derr := dialCDP(targetTab.WebSocketDebuggerURL, 5*time.Second)
		if derr == nil {
			defer conn.Close()
			if !matches && !authFlow && spec.EnforceURL && strings.TrimSpace(spec.URL) != "" {
				if _, nerr := conn.Call("Page.navigate", map[string]any{"url": spec.URL}, 10*time.Second); nerr == nil {
					navigated = true
					spec.LastObservedURL = spec.URL
				}
			}
			if winInfo, werr := cdpSetWindowState(conn, targetTab.ID, ""); werr == nil {
				if bounds, ok := winInfo["bounds"].(map[string]any); ok {
					if ws, ok := bounds["windowState"].(string); ok {
						windowState = ws
					}
				}
				if windowState != "fullscreen" {
					if _, serr := cdpSetWindowState(conn, targetTab.ID, "fullscreen"); serr == nil {
						restoredFullscreen = true
						windowState = "fullscreen"
					}
				}
			}
		}
	}

	return map[string]any{
		"cdp_checked":         true,
		"debug_port":          spec.DebugPort,
		"tab_count":           len(tabs),
		"current_url":         targetTab.URL,
		"expected_url":        spec.URL,
		"url_matches":         matches,
		"auth_flow_paused":    authFlow,
		"navigated":           navigated,
		"window_state":        windowState,
		"restored_fullscreen": restoredFullscreen,
	}, nil
}

// extractJSONPayload extracts the JSON array or object line from command stdout,
// ignoring Windows PowerShell CLIXML progress blocks or extraneous lines.
func extractJSONPayload(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed
	}
	for _, line := range strings.Split(raw, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		if (strings.HasPrefix(l, "{") || strings.HasPrefix(l, "[")) && json.Valid([]byte(l)) {
			return l
		}
	}
	startObj := strings.IndexByte(trimmed, '{')
	startArr := strings.IndexByte(trimmed, '[')
	start := -1
	endChar := byte('}')
	if startArr >= 0 && (startObj < 0 || startArr < startObj) {
		start = startArr
		endChar = ']'
	} else if startObj >= 0 {
		start = startObj
		endChar = '}'
	}
	if start >= 0 {
		if end := strings.LastIndexByte(trimmed, endChar); end > start {
			cand := strings.TrimSpace(trimmed[start : end+1])
			if json.Valid([]byte(cand)) {
				return cand
			}
		}
	}
	return trimmed
}

func parseWatchIntervalSec(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 600, nil
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs < 30 {
			return 0, fmt.Errorf("interval %ds too small (minimum 30s)", secs)
		}
		return secs, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid interval %q: %w", raw, err)
	}
	secs := int(d.Seconds())
	if secs < 30 {
		return 0, fmt.Errorf("interval %s too small (minimum 30s)", s)
	}
	return secs, nil
}

// parseWallIntervalSec parses sub-minute watchdog intervals (minimum 2s) used
// by the continuous multi-monitor wall & Fusion suppressor daemon.
func parseWallIntervalSec(raw string, defaultSec int) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultSec, nil
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs < 2 {
			return 0, fmt.Errorf("wall interval %ds too small (minimum 2s)", secs)
		}
		return secs, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid wall interval %q: %w", raw, err)
	}
	secs := int(d.Seconds())
	if secs < 2 {
		return 0, fmt.Errorf("wall interval %s too small (minimum 2s)", s)
	}
	return secs, nil
}

func autoscreenKioskDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dialtone", "autoscreen", "kiosks")
}

func autoscreenWallConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dialtone", "autoscreen", "wall.json")
}

func autoscreenKioskSpecPath(name string) string {
	return filepath.Join(autoscreenKioskDir(), sanitizeKioskName(name)+".json")
}

func autoscreenKioskProfileDir(name string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dialtone", "autoscreen", "profiles", sanitizeKioskName(name))
}

func autoscreenKioskTaskName(name string) string {
	return "DialtoneAutoscreenKiosk-" + sanitizeKioskName(name)
}

func loadKioskSpec(name string) (*KioskSpec, error) {
	p := autoscreenKioskSpecPath(name)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var spec KioskSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func saveKioskSpec(spec *KioskSpec) error {
	spec.Name = sanitizeKioskName(spec.Name)
	spec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if spec.IntervalSec <= 0 {
		spec.IntervalSec = 600
	}
	if spec.ProfileDir == "" {
		spec.ProfileDir = autoscreenKioskProfileDir(spec.Name)
	}
	if spec.TaskName == "" {
		spec.TaskName = autoscreenKioskTaskName(spec.Name)
	}
	dir := autoscreenKioskDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(autoscreenKioskSpecPath(spec.Name), append(b, '\n'), 0o644)
}

func defaultWallConfig() *KioskWallConfig {
	return &KioskWallConfig{
		IntervalSec:     5,
		EnsureEverySec:  30,
		MinimizeApps:    append([]string(nil), DefaultFusionSuppressApps...),
		AutoStartOnBoot: true,
		TaskName:        defaultKioskWallTaskName,
	}
}

func loadWallConfig() (*KioskWallConfig, error) {
	b, err := os.ReadFile(autoscreenWallConfigPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaultWallConfig(), nil
		}
		return nil, err
	}
	cfg := defaultWallConfig()
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, err
	}
	if cfg.IntervalSec < 2 {
		cfg.IntervalSec = 5
	}
	if cfg.EnsureEverySec < cfg.IntervalSec {
		cfg.EnsureEverySec = 30
	}
	if cfg.TaskName == "" {
		cfg.TaskName = defaultKioskWallTaskName
	}
	return cfg, nil
}

func saveWallConfig(cfg *KioskWallConfig) error {
	if cfg.IntervalSec < 2 {
		cfg.IntervalSec = 5
	}
	if cfg.EnsureEverySec < cfg.IntervalSec {
		cfg.EnsureEverySec = cfg.IntervalSec
	}
	if cfg.TaskName == "" {
		cfg.TaskName = defaultKioskWallTaskName
	}
	cfg.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	p := autoscreenWallConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

func listKioskSpecs() ([]KioskSpec, error) {
	dir := autoscreenKioskDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []KioskSpec{}, nil
		}
		return nil, err
	}
	var out []KioskSpec
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var spec KioskSpec
		if json.Unmarshal(b, &spec) == nil {
			out = append(out, spec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MonitorIndex != out[j].MonitorIndex {
			return out[i].MonitorIndex < out[j].MonitorIndex
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// buildKioskBrowserArgs produces deterministic fullscreen kiosk flags pinned to target monitor.
func buildKioskBrowserArgs(spec *KioskSpec, mon MonitorInfo) []string {
	args := []string{
		"--user-data-dir=" + spec.ProfileDir,
	}
	if spec.DebugPort > 0 {
		args = append(args,
			fmt.Sprintf("--remote-debugging-port=%d", spec.DebugPort),
			"--remote-debugging-address=127.0.0.1",
		)
	}
	args = append(args,
		"--kiosk",
		"--new-window",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-session-crashed-bubble",
		"--disable-infobars",
		"--autoplay-policy=no-user-gesture-required",
		fmt.Sprintf("--window-position=%d,%d", mon.X, mon.Y),
		fmt.Sprintf("--window-size=%d,%d", mon.Width, mon.Height),
		spec.URL,
	)
	return args
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func psStringArray(items []string) string {
	if len(items) == 0 {
		return "@()"
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = psSingleQuote(item)
	}
	return "@(" + strings.Join(parts, ",") + ")"
}

// buildWindowsMinimizeAppsPS generates the Win32 PowerShell script that strips
// HWND_TOPMOST and minimizes any visible window matching the suppression patterns,
// while protecting browsers and system/agent shells.
func buildWindowsMinimizeAppsPS(patterns []string) string {
	protList := make([]string, 0, len(protectedProcessNames))
	for k := range protectedProcessNames {
		protList = append(protList, k)
	}
	sort.Strings(protList)

	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
Add-Type @"
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text;
public class SuppressWin {
  public delegate bool EnumWindowsProc(IntPtr hWnd, IntPtr lParam);
  [DllImport("user32.dll")] public static extern bool EnumWindows(EnumWindowsProc lpEnumFunc, IntPtr lParam);
  [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern bool IsIconic(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern int GetWindowText(IntPtr hWnd, StringBuilder lpString, int nMaxCount);
  [DllImport("user32.dll")] public static extern int GetWindowTextLength(IntPtr hWnd);
  [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr hWnd, out uint lpdwProcessId);
  [DllImport("user32.dll")] public static extern bool ShowWindowAsync(IntPtr hWnd, int nCmdShow);
  [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr hWnd, IntPtr hWndInsertAfter, int X, int Y, int cx, int cy, uint uFlags);
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hWnd, out SRECT lpRect);
  public struct SRECT { public int Left; public int Top; public int Right; public int Bottom; }

  public static List<long[]> CollectVisible() {
    var list = new List<long[]>();
    EnumWindows((hWnd, lParam) => {
      if (!IsWindowVisible(hWnd) || IsIconic(hWnd)) return true;
      SRECT r;
      if (!GetWindowRect(hWnd, out r)) return true;
      if ((r.Right - r.Left) <= 1 || (r.Bottom - r.Top) <= 1) return true;
      uint pid = 0;
      GetWindowThreadProcessId(hWnd, out pid);
      list.Add(new long[] { hWnd.ToInt64(), (long)pid });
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

  public static void ForceMinimize(IntPtr hWnd) {
    IntPtr HWND_NOTOPMOST = new IntPtr(-2);
    SetWindowPos(hWnd, HWND_NOTOPMOST, 0, 0, 0, 0, 0x0001 | 0x0002 | 0x0010);
    ShowWindowAsync(hWnd, 6);
  }
}
"@

$patterns = %s
$protected = @{}
foreach ($p in %s) { $protected[$p] = $true }
$procMap = @{}
foreach ($gp in (Get-Process -ErrorAction SilentlyContinue)) {
  $procMap[[int]$gp.Id] = $gp.ProcessName
}

$minimized = @()
foreach ($pair in [SuppressWin]::CollectVisible()) {
  $hwnd = [IntPtr]$pair[0]
  $pidVal = [int]$pair[1]
  $procName = ''
  if ($procMap.ContainsKey($pidVal)) { $procName = [string]$procMap[$pidVal] }
  $procLow = $procName.ToLowerInvariant()
  if ($protected.ContainsKey($procLow)) { continue }
  $title = [SuppressWin]::ReadTitle($hwnd)
  $titleLow = $title.ToLowerInvariant()
  $matched = $false
  foreach ($pat in $patterns) {
    $pl = ([string]$pat).Trim().ToLowerInvariant()
    if ($pl -eq '') { continue }
    $plNoExe = $pl -replace '\.exe$', ''
    if (($procLow -ne '' -and $procLow.Contains($plNoExe)) -or ($titleLow -ne '' -and $titleLow.Contains($pl))) {
      $matched = $true
      break
    }
  }
  if ($matched) {
    [SuppressWin]::ForceMinimize($hwnd)
    $minimized += [pscustomobject]@{
      pid     = $pidVal
      process = $procName
      title   = $title
      hwnd    = $pair[0]
    }
  }
}
ConvertTo-Json -InputObject @($minimized) -Compress
`, psStringArray(patterns), psStringArray(protList))
}

// buildWindowsWallInstallPS registers DialtoneAutoscreenWall to start at logon
// and stay running via an indefinite ExecutionTimeLimit + 5m restart safety net.
func buildWindowsWallInstallPS(cfg *KioskWallConfig, dtExe, cmdWrapper, user string) string {
	conhostArgs := fmt.Sprintf(`--headless cmd.exe /c "%s"`, cmdWrapper)
	return strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		fmt.Sprintf("$action = New-ScheduledTaskAction -Execute 'conhost.exe' -Argument %s", psSingleQuote(conhostArgs)),
		fmt.Sprintf("$trigBoot = New-ScheduledTaskTrigger -AtLogOn -User %s", psSingleQuote(user)),
		"$trigBoot.Delay = 'PT15S'",
		"$trigKeepAlive = New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval (New-TimeSpan -Minutes 5)",
		fmt.Sprintf("$principal = New-ScheduledTaskPrincipal -UserId %s -LogonType Interactive", psSingleQuote(user)),
		"$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances IgnoreNew -ExecutionTimeLimit (New-TimeSpan -Days 0)",
		fmt.Sprintf("Register-ScheduledTask -TaskName %s -Action $action -Trigger @($trigBoot, $trigKeepAlive) -Principal $principal -Settings $settings -Description %s -Force | Out-Null",
			psSingleQuote(cfg.TaskName),
			psSingleQuote(fmt.Sprintf("Dialtone Autoscreen Multi-Kiosk Wall + App Suppressor (every %ds suppress, %ds ensure)", cfg.IntervalSec, cfg.EnsureEverySec)),
		),
		fmt.Sprintf("try { Start-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue } catch {}", psSingleQuote(cfg.TaskName)),
		fmt.Sprintf("[pscustomobject]@{ ok=$true; task_name=%s; interval_sec=%d; ensure_every_sec=%d; auto_start_on_boot=$true; wrapper=%s; dialtone_bin=%s } | ConvertTo-Json -Compress",
			psSingleQuote(cfg.TaskName), cfg.IntervalSec, cfg.EnsureEverySec, psSingleQuote(cmdWrapper), psSingleQuote(dtExe)),
	}, "\n")
}

func probeKioskURL(targetURL string) (int, error) {
	client := &http.Client{Timeout: 6 * time.Second}
	req, err := http.NewRequest(http.MethodHead, targetURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func cmdMonitors(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("monitors", flag.ContinueOnError)
	fs.SetOutput(stderr)
	_ = fs.Bool("json", true, "Emit JSON output")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true})); err != nil {
		return 2
	}
	monitors, err := enumeratePhysicalMonitors()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen monitors: %v\n", err)
		return 1
	}
	sorted := sortMonitorsLeftToRight(monitors)
	return printJSON(stdout, map[string]any{
		"ok":       true,
		"order":    "left-to-right",
		"count":    len(sorted),
		"monitors": sorted,
	})
}

func cmdKiosk(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprintln(stdout, `usage: dialtone autoscreen kiosk <subcommand> [flags]

Subcommands:
  install    Save kiosk spec, launch fullscreen on monitor N (left-to-right), register auto-start on restart + watchdog
  ensure     Ensure one (--name) or all (--all) kiosk browsers are fullscreen on target monitor + URL, and minimize suppressed apps
  start      Alias for ensure
  wall       Configure, run, or --install the continuous multi-monitor kiosk wall + Fusion suppressor watchdog (DialtoneAutoscreenWall)
  watch      Run persistent foreground/daemon watchdog loop (--name NAME or --all)
  capture    Inspect currently open Chrome/Edge windows across monitors (and optionally --install pinned kiosks + wall watchdog)
  minimize   Immediately clear TOPMOST and minimize visible windows for suppressed apps (default: Autodesk Fusion)
  status     Inspect kiosk specs, live PIDs, CDP URLs, monitor bounds, scheduled wall watchdog, and URL status
  shot       Capture PNG screenshot of monitor N (transfers over Dialtone blob with --node)
  stop       Stop one (--name) or all (--all) kiosk browser processes
  uninstall  Stop kiosk browser(s) and remove scheduled auto-restart/watchdog/wall task and spec(s)`)
		return 0
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "install":
		return cmdKioskInstallOrEnsure(true, rest, stdout, stderr)
	case "ensure", "start":
		return cmdKioskInstallOrEnsure(false, rest, stdout, stderr)
	case "wall":
		return cmdKioskWall(rest, stdout, stderr)
	case "watch":
		return cmdKioskWatch(rest, stdout, stderr)
	case "capture":
		return cmdKioskCapture(rest, stdout, stderr)
	case "minimize", "suppress":
		return cmdKioskMinimize(rest, stdout, stderr)
	case "status":
		return cmdKioskStatus(rest, stdout, stderr)
	case "shot", "screenshot":
		return cmdKioskShot(rest, stdout, stderr)
	case "stop":
		return cmdKioskStopOrUninstall(false, rest, stdout, stderr)
	case "uninstall", "remove":
		return cmdKioskStopOrUninstall(true, rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk: unknown subcommand %q\n", sub)
		return 2
	}
}

func cmdKioskInstallOrEnsure(installDaemon bool, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "panopticon", "Kiosk instance name")
	allFlag := fs.Bool("all", false, "Ensure all saved kiosk specs")
	urlVal := fs.String("url", "", "Target dashboard URL to keep open in kiosk mode")
	monitorIdx := fs.Int("monitor", 0, "1-based monitor index sorted left-to-right (2 = second from left)")
	monitorDev := fs.String("device", "", "Optional explicit display device name (e.g. \\\\.\\DISPLAY3)")
	interval := fs.String("interval", "", "Watchdog check interval (default 10m)")
	debugPort := fs.Int("debug-port", -1, "Localhost Chrome DevTools port for URL verification (default 9300+monitor, 0 disables)")
	enforceURL := fs.Bool("enforce-url", true, "Navigate back to --url via CDP if tab drifts")
	minimizeApps := fs.String("minimize-apps", "", "Comma-separated process/title patterns to keep minimized (e.g. Fusion360,Autodesk Fusion)")
	closeProfile := fs.String("close-profile", "", "Optional legacy Chrome profile directory substring to close before launching")
	forceRestart := fs.Bool("force-restart", false, "Close and relaunch kiosk window even if already alive")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"all":           true,
		"enforce-url":   true,
		"force-restart": true,
	})); err != nil {
		return 2
	}

	if *allFlag {
		return cmdKioskEnsureAll(parseCSVApps(*minimizeApps), *forceRestart, stdout, stderr)
	}

	cleanName := sanitizeKioskName(*name)
	spec, _ := loadKioskSpec(cleanName)
	if spec == nil {
		spec = &KioskSpec{
			Name:            cleanName,
			MonitorIndex:    2,
			IntervalSec:     600,
			AutoStartOnBoot: true,
			EnforceURL:      true,
			ProfileDir:      autoscreenKioskProfileDir(cleanName),
			TaskName:        autoscreenKioskTaskName(cleanName),
		}
	}
	if strings.TrimSpace(*urlVal) != "" {
		spec.URL = strings.TrimSpace(*urlVal)
	}
	if *monitorIdx > 0 {
		spec.MonitorIndex = *monitorIdx
	}
	if strings.TrimSpace(*monitorDev) != "" {
		spec.MonitorDevice = strings.TrimSpace(*monitorDev)
	}
	if *debugPort >= 0 {
		spec.DebugPort = *debugPort
	} else if spec.DebugPort == 0 && installDaemon {
		spec.DebugPort = defaultKioskDebugPort(spec.MonitorIndex)
	}
	spec.EnforceURL = *enforceURL
	if apps := parseCSVApps(*minimizeApps); len(apps) > 0 {
		spec.MinimizeApps = apps
	}
	if strings.TrimSpace(*interval) != "" {
		secs, err := parseWatchIntervalSec(*interval)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk: %v\n", err)
			return 2
		}
		spec.IntervalSec = secs
	}
	if spec.URL == "" {
		_, _ = fmt.Fprintln(stderr, "dialtone autoscreen kiosk: --url is required (or install first)")
		return 2
	}
	if err := saveKioskSpec(spec); err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk: save spec failed: %v\n", err)
		return 1
	}

	res, err := ensureKioskLocal(spec, *closeProfile, *forceRestart)
	if err != nil {
		spec.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
		spec.LastError = err.Error()
		_ = saveKioskSpec(spec)
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk: %v\n", err)
		return 1
	}

	if len(spec.MinimizeApps) > 0 {
		if minList, merr := minimizeSuppressedAppsLocal(spec.MinimizeApps); merr == nil {
			res["minimized_apps"] = minList
			res["minimized_count"] = len(minList)
		}
	}

	if installDaemon {
		daemonInfo, err := installKioskDaemonLocal(spec)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk install daemon failed: %v\n", err)
			return 1
		}
		res["daemon"] = daemonInfo
	}
	_ = saveKioskSpec(spec)
	res["spec_path"] = autoscreenKioskSpecPath(spec.Name)
	return printJSON(stdout, res)
}

func resolveWallSuppressPatterns(explicit []string, specs []KioskSpec) []string {
	wallCfg, _ := loadWallConfig()
	var wallApps []string
	if wallCfg != nil {
		wallApps = wallCfg.MinimizeApps
	}
	var specApps []string
	for _, s := range specs {
		specApps = append(specApps, s.MinimizeApps...)
	}
	merged := mergeAppLists(explicit, wallApps, specApps)
	if len(merged) == 0 {
		return append([]string(nil), DefaultFusionSuppressApps...)
	}
	return merged
}

func cmdKioskEnsureAll(explicitApps []string, forceRestart bool, stdout, stderr io.Writer) int {
	specs, err := listKioskSpecs()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk ensure --all: %v\n", err)
		return 1
	}
	patterns := resolveWallSuppressPatterns(explicitApps, specs)
	minimizedBefore, _ := minimizeSuppressedAppsLocal(patterns)

	results := make([]map[string]any, 0, len(specs))
	failures := 0
	for i := range specs {
		spec := &specs[i]
		res, err := ensureKioskLocal(spec, "", forceRestart)
		if err != nil {
			failures++
			spec.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
			spec.LastError = err.Error()
			_ = saveKioskSpec(spec)
			results = append(results, map[string]any{
				"ok":      false,
				"name":    spec.Name,
				"monitor": spec.MonitorIndex,
				"url":     spec.URL,
				"error":   err.Error(),
			})
			continue
		}
		_ = saveKioskSpec(spec)
		results = append(results, res)
	}
	minimizedAfter, _ := minimizeSuppressedAppsLocal(patterns)
	allMinimized := append(minimizedBefore, minimizedAfter...)

	return printJSON(stdout, map[string]any{
		"ok":              failures == 0,
		"kiosk_count":     len(specs),
		"failures":        failures,
		"kiosks":          results,
		"suppress_apps":   patterns,
		"minimized_count": len(allMinimized),
		"minimized":       allMinimized,
	})
}

func cmdKioskMinimize(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk minimize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	appsFlag := fs.String("apps", "", "Comma-separated process/title patterns to minimize (default Autodesk Fusion)")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
	}
	patterns := parseCSVApps(*appsFlag)
	if len(patterns) == 0 {
		wallCfg, _ := loadWallConfig()
		if wallCfg != nil && len(wallCfg.MinimizeApps) > 0 {
			patterns = wallCfg.MinimizeApps
		} else {
			patterns = append([]string(nil), DefaultFusionSuppressApps...)
		}
	}
	minimized, err := minimizeSuppressedAppsLocal(patterns)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk minimize: %v\n", err)
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":              true,
		"patterns":        patterns,
		"minimized_count": len(minimized),
		"minimized":       minimized,
	})
}

func cmdKioskWall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk wall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	installFlag := fs.Bool("install", false, "Register and start persistent logon + watchdog daemon (DialtoneAutoscreenWall)")
	interval := fs.String("interval", "", "App-suppression tick interval (default 5s, minimum 2s)")
	ensureEvery := fs.String("ensure-every", "", "Browser fullscreen/URL ensure interval (default 30s, minimum 2s)")
	minimizeApps := fs.String("minimize-apps", "", "Comma-separated process/title patterns to keep minimized (default Fusion360,Autodesk Fusion,AdskIdentityManager,FusionLauncher,AcCefSubprocess)")
	once := fs.Bool("once", false, "Run one wall pass and exit")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"install": true,
		"once":    true,
	})); err != nil {
		return 2
	}

	cfg, err := loadWallConfig()
	if err != nil {
		cfg = defaultWallConfig()
	}
	if strings.TrimSpace(*interval) != "" {
		sec, err := parseWallIntervalSec(*interval, 5)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk wall: %v\n", err)
			return 2
		}
		cfg.IntervalSec = sec
	}
	if strings.TrimSpace(*ensureEvery) != "" {
		sec, err := parseWallIntervalSec(*ensureEvery, 30)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk wall: %v\n", err)
			return 2
		}
		cfg.EnsureEverySec = sec
	}
	if apps := parseCSVApps(*minimizeApps); len(apps) > 0 {
		cfg.MinimizeApps = apps
	}
	if len(cfg.MinimizeApps) == 0 {
		cfg.MinimizeApps = append([]string(nil), DefaultFusionSuppressApps...)
	}
	if err := saveWallConfig(cfg); err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk wall: save config: %v\n", err)
		return 1
	}

	if *installFlag {
		// Run one immediate suppress + ensure pass, then install and start DialtoneAutoscreenWall.
		specs, _ := listKioskSpecs()
		minList, _ := minimizeSuppressedAppsLocal(cfg.MinimizeApps)
		ensured := make([]map[string]any, 0, len(specs))
		for i := range specs {
			spec := &specs[i]
			if res, eerr := ensureKioskLocal(spec, "", false); eerr == nil {
				_ = saveKioskSpec(spec)
				ensured = append(ensured, res)
			} else {
				ensured = append(ensured, map[string]any{"ok": false, "name": spec.Name, "error": eerr.Error()})
			}
		}
		daemonInfo, err := installKioskWallDaemonLocal(cfg)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk wall install failed: %v\n", err)
			return 1
		}
		return printJSON(stdout, map[string]any{
			"ok":              true,
			"wall":            cfg,
			"wall_path":       autoscreenWallConfigPath(),
			"daemon":          daemonInfo,
			"kiosk_count":     len(specs),
			"kiosks":          ensured,
			"minimized_count": len(minList),
			"minimized":       minList,
		})
	}

	return runKioskWallLoop(cfg, *once, stdout, stderr)
}

func runKioskWallLoop(cfg *KioskWallConfig, once bool, stdout, stderr io.Writer) int {
	if cfg.IntervalSec < 2 {
		cfg.IntervalSec = 5
	}
	if cfg.EnsureEverySec < cfg.IntervalSec {
		cfg.EnsureEverySec = cfg.IntervalSec
	}
	ensureEveryTicks := cfg.EnsureEverySec / cfg.IntervalSec
	if ensureEveryTicks < 1 {
		ensureEveryTicks = 1
	}

	tick := 0
	runTick := func() {
		if fresh, err := loadWallConfig(); err == nil && fresh != nil {
			cfg = fresh
		}
		specs, err := listKioskSpecs()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s ERROR kiosk.go:runKioskWallLoop:0 list specs failed: %v\n",
				time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), err)
			return
		}
		patterns := resolveWallSuppressPatterns(cfg.MinimizeApps, specs)
		minList, merr := minimizeSuppressedAppsLocal(patterns)
		if merr != nil {
			_, _ = fmt.Fprintf(stderr, "%s WARN kiosk.go:runKioskWallLoop:0 minimize failed: %v\n",
				time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), merr)
		} else if len(minList) > 0 {
			_, _ = fmt.Fprintf(stdout, "%s INFO kiosk.go:runKioskWallLoop:0 suppressed=%d\n",
				time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), len(minList))
		}

		if tick%ensureEveryTicks == 0 {
			for i := range specs {
				spec := &specs[i]
				res, eerr := ensureKioskLocal(spec, "", false)
				if eerr != nil {
					_, _ = fmt.Fprintf(stderr, "%s ERROR kiosk.go:runKioskWallLoop:0 kiosk=%s ensure failed: %v\n",
						time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), spec.Name, eerr)
					continue
				}
				_ = saveKioskSpec(spec)
				_, _ = fmt.Fprintf(stdout, "%s INFO kiosk.go:runKioskWallLoop:0 kiosk=%s monitor=%d action=%v pid=%v url_ok=%v\n",
					time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), spec.Name, spec.MonitorIndex, res["action"], res["pid"], res["url_matches"])
			}
			_, _ = minimizeSuppressedAppsLocal(patterns)
		}
		tick++
	}

	runTick()
	if once {
		return 0
	}
	ticker := time.NewTicker(time.Duration(cfg.IntervalSec) * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		runTick()
	}
	return 0
}

func cmdKioskWatch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "panopticon", "Kiosk instance name")
	allFlag := fs.Bool("all", false, "Watch all saved kiosks and keep suppressed apps minimized")
	interval := fs.String("interval", "", "Override watch interval (e.g. 10m for single kiosk, 5s for --all)")
	ensureEvery := fs.String("ensure-every", "", "Browser ensure interval in --all mode (default 30s)")
	minimizeApps := fs.String("minimize-apps", "", "Comma-separated process/title patterns to keep minimized")
	once := fs.Bool("once", false, "Run one ensure pass and exit")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"all":  true,
		"once": true,
	})); err != nil {
		return 2
	}

	if *allFlag {
		cfg, err := loadWallConfig()
		if err != nil {
			cfg = defaultWallConfig()
		}
		if strings.TrimSpace(*interval) != "" {
			sec, err := parseWallIntervalSec(*interval, 5)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk watch: %v\n", err)
				return 2
			}
			cfg.IntervalSec = sec
		}
		if strings.TrimSpace(*ensureEvery) != "" {
			sec, err := parseWallIntervalSec(*ensureEvery, 30)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk watch: %v\n", err)
				return 2
			}
			cfg.EnsureEverySec = sec
		}
		if apps := parseCSVApps(*minimizeApps); len(apps) > 0 {
			cfg.MinimizeApps = apps
		}
		return runKioskWallLoop(cfg, *once, stdout, stderr)
	}

	spec, err := loadKioskSpec(*name)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk watch: load spec %q: %v\n", *name, err)
		return 1
	}
	secs := spec.IntervalSec
	if strings.TrimSpace(*interval) != "" {
		parsed, err := parseWatchIntervalSec(*interval)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk watch: %v\n", err)
			return 2
		}
		secs = parsed
	}
	if secs < 30 {
		secs = 600
	}
	extraApps := parseCSVApps(*minimizeApps)

	runOnce := func() {
		patterns := mergeAppLists(extraApps, spec.MinimizeApps)
		if len(patterns) > 0 {
			_, _ = minimizeSuppressedAppsLocal(patterns)
		}
		res, err := ensureKioskLocal(spec, "", false)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s ERROR kiosk.go:cmdKioskWatch:0 kiosk=%s ensure failed: %v\n",
				time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), spec.Name, err)
			return
		}
		_ = saveKioskSpec(spec)
		_, _ = fmt.Fprintf(stdout, "%s INFO kiosk.go:cmdKioskWatch:0 kiosk=%s monitor=%d action=%v pid=%v http=%v\n",
			time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), spec.Name, spec.MonitorIndex, res["action"], res["pid"], res["http_status"])
	}

	runOnce()
	if *once {
		return 0
	}
	ticker := time.NewTicker(time.Duration(secs) * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if fresh, err := loadKioskSpec(*name); err == nil {
			spec = fresh
		}
		runOnce()
	}
	return 0
}

func cmdKioskCapture(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk capture", flag.ContinueOnError)
	fs.SetOutput(stderr)
	installFlag := fs.Bool("install", false, "Save discovered browsers as pinned KioskSpecs and install DialtoneAutoscreenWall")
	relaunchFlag := fs.Bool("relaunch", false, "When used with --install, relaunch discovered browsers in dedicated fullscreen --kiosk profiles with CDP URL lock")
	interval := fs.String("interval", "5s", "Wall app-suppression interval when --install is set")
	ensureEvery := fs.String("ensure-every", "30s", "Wall browser ensure interval when --install is set")
	minimizeApps := fs.String("minimize-apps", "", "Comma-separated process/title patterns to suppress (default Autodesk Fusion)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"install":  true,
		"relaunch": true,
	})); err != nil {
		return 2
	}

	browsers, monitors, err := captureOpenBrowsersLocal()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk capture: %v\n", err)
		return 1
	}

	resp := map[string]any{
		"ok":       true,
		"monitors": monitors,
		"count":    len(browsers),
		"browsers": browsers,
	}

	if !*installFlag {
		return printJSON(stdout, resp)
	}

	intervalSec, err := parseWallIntervalSec(*interval, 5)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk capture: %v\n", err)
		return 2
	}
	ensureSec, err := parseWallIntervalSec(*ensureEvery, 30)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk capture: %v\n", err)
		return 2
	}
	apps := parseCSVApps(*minimizeApps)
	if len(apps) == 0 {
		apps = append([]string(nil), DefaultFusionSuppressApps...)
	}

	existingSpecs, _ := listKioskSpecs()
	byMonitor := map[int]KioskSpec{}
	for _, es := range existingSpecs {
		byMonitor[es.MonitorIndex] = es
	}

	installed := make([]map[string]any, 0, len(browsers))
	skipped := make([]map[string]any, 0)
	for _, bw := range browsers {
		targetURL := strings.TrimSpace(bw.URL)
		if targetURL == "" {
			skipped = append(skipped, map[string]any{
				"monitor": bw.Monitor.Index,
				"title":   bw.Title,
				"reason":  "could not extract active URL; pass explicit `kiosk install --name ... --monitor N --url ...`",
			})
			continue
		}
		kioskName := bw.SuggestedName
		if prev, ok := byMonitor[bw.Monitor.Index]; ok && prev.Name != "" {
			kioskName = prev.Name
		}
		if kioskName == "" {
			kioskName = fmt.Sprintf("monitor-%d", bw.Monitor.Index)
		}
		debugPort := bw.DebugPort
		if debugPort <= 0 {
			debugPort = defaultKioskDebugPort(bw.Monitor.Index)
		}
		spec := &KioskSpec{
			Name:            sanitizeKioskName(kioskName),
			URL:             targetURL,
			MonitorIndex:    bw.Monitor.Index,
			IntervalSec:     600,
			AutoStartOnBoot: true,
			ProfileDir:      autoscreenKioskProfileDir(kioskName),
			TaskName:        autoscreenKioskTaskName(kioskName),
			DebugPort:       debugPort,
			EnforceURL:      true,
			MinimizeApps:    apps,
		}
		if err := saveKioskSpec(spec); err != nil {
			skipped = append(skipped, map[string]any{
				"name":   spec.Name,
				"reason": err.Error(),
			})
			continue
		}
		entry := map[string]any{
			"name":       spec.Name,
			"monitor":    spec.MonitorIndex,
			"device":     spec.MonitorDevice,
			"url":        spec.URL,
			"debug_port": spec.DebugPort,
			"spec_path":  autoscreenKioskSpecPath(spec.Name),
		}
		if *relaunchFlag {
			res, eerr := ensureKioskLocal(spec, bw.UserDataDir, true)
			if eerr != nil {
				entry["ensure_error"] = eerr.Error()
			} else {
				_ = saveKioskSpec(spec)
				entry["ensure"] = res
			}
		}
		installed = append(installed, entry)
	}

	wallCfg := &KioskWallConfig{
		IntervalSec:     intervalSec,
		EnsureEverySec:  ensureSec,
		MinimizeApps:    apps,
		AutoStartOnBoot: true,
		TaskName:        defaultKioskWallTaskName,
	}
	_ = saveWallConfig(wallCfg)
	daemonInfo, derr := installKioskWallDaemonLocal(wallCfg)
	minList, _ := minimizeSuppressedAppsLocal(apps)

	resp["installed"] = installed
	resp["skipped"] = skipped
	resp["wall"] = wallCfg
	resp["minimized_count"] = len(minList)
	resp["minimized"] = minList
	if derr != nil {
		resp["daemon_error"] = derr.Error()
	} else {
		resp["daemon"] = daemonInfo
	}
	return printJSON(stdout, resp)
}

func cmdKioskStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "Optional kiosk name (default lists all)")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
	}
	monitors, _ := enumeratePhysicalMonitors()
	sorted := sortMonitorsLeftToRight(monitors)
	var specs []KioskSpec
	if strings.TrimSpace(*name) != "" {
		spec, err := loadKioskSpec(*name)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk status: %v\n", err)
			return 1
		}
		specs = []KioskSpec{*spec}
	} else {
		var err error
		specs, err = listKioskSpecs()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk status: %v\n", err)
			return 1
		}
	}
	statuses := make([]map[string]any, 0, len(specs))
	for i := range specs {
		st := inspectKioskStatusLocal(&specs[i], sorted)
		if specs[i].DebugPort > 0 {
			if tabs, err := cdpListTabs(specs[i].DebugPort); err == nil && len(tabs) > 0 {
				st["current_url"] = tabs[0].URL
				st["url_matches"] = kioskURLMatches(tabs[0].URL, specs[i].URL)
			}
		}
		statuses = append(statuses, st)
	}
	wallCfg, _ := loadWallConfig()
	wallStatus := inspectKioskWallStatusLocal(wallCfg)
	return printJSON(stdout, map[string]any{
		"ok":       true,
		"monitors": sorted,
		"kiosks":   statuses,
		"wall":     wallStatus,
	})
}

func cmdKioskShot(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk shot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "Optional kiosk name to infer target monitor")
	monitorIdx := fs.Int("monitor", 0, "1-based monitor index sorted left-to-right")
	monitorDev := fs.String("device", "", "Optional explicit display device name")
	outPath := fs.String("out", "", "Output PNG path")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
	}
	idx := *monitorIdx
	dev := strings.TrimSpace(*monitorDev)
	if idx <= 0 && dev == "" && strings.TrimSpace(*name) != "" {
		if spec, err := loadKioskSpec(*name); err == nil {
			idx = spec.MonitorIndex
			dev = spec.MonitorDevice
		}
	}
	if idx <= 0 && dev == "" {
		idx = 2
	}
	targetOut := strings.TrimSpace(*outPath)
	if targetOut == "" {
		targetOut = filepath.Join(os.TempDir(), fmt.Sprintf("autoscreen-kiosk-monitor%d.png", idx))
	}
	mon, bytesWritten, err := captureMonitorScreenshotLocal(idx, dev, targetOut)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk shot: %v\n", err)
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":      true,
		"monitor": mon,
		"out":     targetOut,
		"bytes":   bytesWritten,
	})
}

func cmdKioskStopOrUninstall(uninstall bool, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "panopticon", "Kiosk instance name")
	allFlag := fs.Bool("all", false, "Stop/uninstall all kiosks and the wall watchdog daemon")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"all": true})); err != nil {
		return 2
	}
	if *allFlag {
		specs, _ := listKioskSpecs()
		results := make([]map[string]any, 0, len(specs))
		for i := range specs {
			res, err := stopKioskLocal(&specs[i], uninstall)
			if err != nil {
				results = append(results, map[string]any{"ok": false, "name": specs[i].Name, "error": err.Error()})
			} else {
				results = append(results, res)
			}
			if uninstall {
				_ = os.Remove(autoscreenKioskSpecPath(specs[i].Name))
			}
		}
		wallCfg, _ := loadWallConfig()
		wallRes, _ := stopKioskWallDaemonLocal(wallCfg, uninstall)
		if uninstall {
			_ = os.Remove(autoscreenWallConfigPath())
		}
		return printJSON(stdout, map[string]any{
			"ok":     true,
			"kiosks": results,
			"wall":   wallRes,
		})
	}

	cleanName := sanitizeKioskName(*name)
	spec, _ := loadKioskSpec(cleanName)
	if spec == nil {
		spec = &KioskSpec{
			Name:       cleanName,
			ProfileDir: autoscreenKioskProfileDir(cleanName),
			TaskName:   autoscreenKioskTaskName(cleanName),
		}
	}
	res, err := stopKioskLocal(spec, uninstall)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen kiosk: %v\n", err)
		return 1
	}
	if uninstall {
		_ = os.Remove(autoscreenKioskSpecPath(cleanName))
	}
	return printJSON(stdout, res)
}
