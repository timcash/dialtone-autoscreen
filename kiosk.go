package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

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

// KioskSpec persists desired kiosk monitor placement, auto-restart, and 10m watchdog policy.
type KioskSpec struct {
	Name            string `json:"name"`
	URL             string `json:"url"`
	MonitorIndex    int    `json:"monitor_index"`
	MonitorDevice   string `json:"monitor_device,omitempty"`
	IntervalSec     int    `json:"interval_sec"`
	AutoStartOnBoot bool   `json:"auto_start_on_boot"`
	ProfileDir      string `json:"profile_dir"`
	TaskName        string `json:"task_name"`
	BrowserPath     string `json:"browser_path,omitempty"`
	PID             int    `json:"pid,omitempty"`
	LastCheckedAt   string `json:"last_checked_at,omitempty"`
	LastRestartedAt string `json:"last_restarted_at,omitempty"`
	LastHTTPStatus  int    `json:"last_http_status,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	UpdatedAt       string `json:"updated_at"`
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

func autoscreenKioskDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dialtone", "autoscreen", "kiosks")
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
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// buildKioskBrowserArgs produces deterministic fullscreen kiosk flags pinned to target monitor.
func buildKioskBrowserArgs(spec *KioskSpec, mon MonitorInfo) []string {
	return []string{
		"--user-data-dir=" + spec.ProfileDir,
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
	}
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
  install    Save kiosk spec, launch fullscreen on monitor N (left-to-right), register auto-start on restart + 10m watchdog
  ensure     Ensure kiosk browser is running fullscreen on monitor N (relaunch/reposition if closed or moved)
  start      Alias for ensure
  watch      Run persistent foreground/daemon watchdog loop checking every --interval (default 10m)
  status     Inspect kiosk spec, live process/monitor bounds, scheduled watchdog, and URL status
  shot       Capture PNG screenshot of monitor N (transfers over Dialtone blob with --node)
  stop       Stop the kiosk browser process for --name
  uninstall  Stop kiosk browser and remove scheduled auto-restart/watchdog task and spec`)
		return 0
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "install":
		return cmdKioskInstallOrEnsure(true, rest, stdout, stderr)
	case "ensure", "start":
		return cmdKioskInstallOrEnsure(false, rest, stdout, stderr)
	case "watch":
		return cmdKioskWatch(rest, stdout, stderr)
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
	urlVal := fs.String("url", "", "Target dashboard URL to keep open in kiosk mode")
	monitorIdx := fs.Int("monitor", 0, "1-based monitor index sorted left-to-right (2 = second from left)")
	monitorDev := fs.String("device", "", "Optional explicit display device name (e.g. \\\\.\\DISPLAY3)")
	interval := fs.String("interval", "", "Watchdog check interval (default 10m)")
	closeProfile := fs.String("close-profile", "", "Optional legacy Chrome profile directory substring to close before launching")
	forceRestart := fs.Bool("force-restart", false, "Close and relaunch kiosk window even if already alive")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"force-restart": true})); err != nil {
		return 2
	}

	cleanName := sanitizeKioskName(*name)
	spec, _ := loadKioskSpec(cleanName)
	if spec == nil {
		spec = &KioskSpec{
			Name:            cleanName,
			MonitorIndex:    2,
			IntervalSec:     600,
			AutoStartOnBoot: true,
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

func cmdKioskWatch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kiosk watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "panopticon", "Kiosk instance name")
	interval := fs.String("interval", "", "Override watch interval (e.g. 10m)")
	once := fs.Bool("once", false, "Run one ensure pass and exit")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"once": true})); err != nil {
		return 2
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

	runOnce := func() {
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
		statuses = append(statuses, inspectKioskStatusLocal(&specs[i], sorted))
	}
	return printJSON(stdout, map[string]any{
		"ok":       true,
		"monitors": sorted,
		"kiosks":   statuses,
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
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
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
