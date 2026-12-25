package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestSortAndSelectMonitorsLeftToRight(t *testing.T) {
	// Exact Legion PC 4-monitor topology reported in arbitrary OS enumeration order.
	raw := []MonitorInfo{
		{DeviceName: `\\.\DISPLAY4`, Primary: true, X: 0, Y: 0, Width: 2560, Height: 1440},
		{DeviceName: `\\.\DISPLAY2`, Primary: false, X: -2048, Y: 0, Width: 2048, Height: 1280},
		{DeviceName: `\\.\DISPLAY1`, Primary: false, X: -6144, Y: 0, Width: 2048, Height: 1280},
		{DeviceName: `\\.\DISPLAY3`, Primary: false, X: -4096, Y: 0, Width: 2048, Height: 1280},
	}
	sorted := sortMonitorsLeftToRight(raw)
	if len(sorted) != 4 {
		t.Fatalf("expected 4 monitors, got %d", len(sorted))
	}
	wantOrder := []string{`\\.\DISPLAY1`, `\\.\DISPLAY3`, `\\.\DISPLAY2`, `\\.\DISPLAY4`}
	for i, wantDev := range wantOrder {
		if sorted[i].DeviceName != wantDev || sorted[i].Index != i+1 {
			t.Fatalf("slot %d: got %+v, want device %s index %d", i, sorted[i], wantDev, i+1)
		}
	}

	// Second from the left must be \\.\DISPLAY3 (-4096,0 2048x1280).
	mon2, err := selectMonitor(raw, 2, "")
	if err != nil {
		t.Fatalf("selectMonitor(2): %v", err)
	}
	if mon2.DeviceName != `\\.\DISPLAY3` || mon2.X != -4096 || mon2.Width != 2048 || mon2.Height != 1280 {
		t.Fatalf("unexpected monitor #2: %+v", mon2)
	}

	// Device selection overrides index.
	monDev, err := selectMonitor(raw, 1, `\\.\display4`)
	if err != nil || monDev.DeviceName != `\\.\DISPLAY4` || monDev.Index != 4 {
		t.Fatalf("unexpected monitor by device: %+v err=%v", monDev, err)
	}

	// Out-of-range monitor returns error.
	if _, err := selectMonitor(raw, 5, ""); err == nil {
		t.Fatalf("expected error for out-of-range monitor 5")
	}
}

func TestParseWatchIntervalAndKioskArgs(t *testing.T) {
	secs, err := parseWatchIntervalSec("10m")
	if err != nil || secs != 600 {
		t.Fatalf("parseWatchIntervalSec(10m) = %d, %v", secs, err)
	}
	secsDefault, err := parseWatchIntervalSec("")
	if err != nil || secsDefault != 600 {
		t.Fatalf("parseWatchIntervalSec('') = %d, %v", secsDefault, err)
	}
	if _, err := parseWatchIntervalSec("10s"); err == nil {
		t.Fatalf("expected error for sub-30s interval")
	}

	spec := &KioskSpec{
		Name:       "panopticon",
		URL:        "https://build-2-1.tail3786ed.ts.net:9443/",
		ProfileDir: `C:\Users\timca\.dialtone\autoscreen\profiles\panopticon`,
	}
	mon := MonitorInfo{Index: 2, DeviceName: `\\.\DISPLAY3`, X: -4096, Y: 0, Width: 2048, Height: 1280}
	args := buildKioskBrowserArgs(spec, mon)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--kiosk",
		"--new-window",
		"--window-position=-4096,0",
		"--window-size=2048,1280",
		"https://build-2-1.tail3786ed.ts.net:9443/",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("kiosk browser args missing %q: %v", want, args)
		}
	}
}

func TestExtractAdminFlagsAndBuildExecArgs(t *testing.T) {
	admin, reason, rest := extractAdminFlags([]string{
		"install", "--name", "panopticon", "--admin", "--reason", "pin kiosk", "--monitor", "2",
	})
	if !admin || reason != "pin kiosk" {
		t.Fatalf("got admin=%v reason=%q", admin, reason)
	}
	if strings.Join(rest, " ") != "install --name panopticon --monitor 2" {
		t.Fatalf("unexpected rest: %v", rest)
	}

	execArgs := buildDialtoneExecArgs("legion-metal", "powershell", admin, reason, "90s", "echo hi")
	joined := strings.Join(execArgs, " ")
	for _, want := range []string{"exec --node legion-metal", "--admin", "--reason pin kiosk", "--timeout 90s"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("exec args missing %q: %v", want, execArgs)
		}
	}
}

func TestKioskSpecRoundTripAndHelp(t *testing.T) {
	tmpHome := t.TempDir()
	origHome := os.Getenv("HOME")
	t.Setenv("HOME", tmpHome)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	spec := &KioskSpec{
		Name:            "Panopticon Shop!",
		URL:             "https://build-2-1.tail3786ed.ts.net:9443/",
		MonitorIndex:    2,
		MonitorDevice:   `\\.\DISPLAY3`,
		IntervalSec:     600,
		AutoStartOnBoot: true,
	}
	if err := saveKioskSpec(spec); err != nil {
		t.Fatalf("saveKioskSpec: %v", err)
	}
	loaded, err := loadKioskSpec("panopticon-shop")
	if err != nil {
		t.Fatalf("loadKioskSpec: %v", err)
	}
	if loaded.URL != spec.URL || loaded.MonitorIndex != 2 || loaded.IntervalSec != 600 || loaded.TaskName != "DialtoneAutoscreenKiosk-panopticon-shop" {
		t.Fatalf("unexpected loaded spec: %+v", loaded)
	}

	var out, errBuf bytes.Buffer
	if code := Run([]string{"kiosk", "help"}, &out, &errBuf); code != 0 {
		t.Fatalf("kiosk help exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"install", "ensure", "watch", "status", "shot", "stop", "uninstall"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("kiosk help missing %q", want)
		}
	}
}

func TestExtractJSONPayloadWithPowerShellCLIXML(t *testing.T) {
	raw := "#< CLIXML\r\n" +
		`[{"device_name":"\\\\.\\DISPLAY1","primary":false,"x":-6144,"y":0,"width":2048,"height":1280},{"device_name":"\\\\.\\DISPLAY3","primary":false,"x":-4096,"y":0,"width":2048,"height":1280}]` + "\r\n" +
		`<Objs Version="1.1.0.1" xmlns="http://schemas.microsoft.com/powershell/2004/04"><Obj S="progress"><AV>Preparing modules for first use.</AV></Obj></Objs>`
	got := extractJSONPayload(raw)
	if !strings.HasPrefix(got, "[") || !strings.Contains(got, "DISPLAY3") || strings.Contains(got, "CLIXML") {
		t.Fatalf("extractJSONPayload failed: %q", got)
	}
}

func TestFusionWindowSuppressionRules(t *testing.T) {
	patterns := DefaultFusionSuppressApps
	cases := []struct {
		proc  string
		title string
		want  bool
	}{
		{"Fusion360.exe", "Autodesk Fusion - Untitled", true},
		{"AdskIdentityManager.exe", "Autodesk Sign In", true},
		{"AcCefSubprocess.exe", "Fusion Update", true},
		{"QtWebEngineProcess", "Autodesk Fusion Render", true},
		// Protected browsers & agent processes must NEVER be minimized even if title mentions Fusion.
		{"chrome.exe", "Autodesk Fusion 360 Docs - Google Chrome", false},
		{"msedge.exe", "Fusion360 Viewer", false},
		{"Antigravity.exe", "Fusion360 task", false},
		{"dialtone.exe", "dialtone", false},
		{"explorer.exe", "Desktop", false},
		{"notepad.exe", "notes.txt", false},
	}
	for _, tc := range cases {
		got := shouldSuppressWindow(tc.proc, tc.title, patterns)
		if got != tc.want {
			t.Fatalf("shouldSuppressWindow(%q, %q) = %v, want %v", tc.proc, tc.title, got, tc.want)
		}
	}

	ps := buildWindowsMinimizeAppsPS(patterns)
	if strings.Contains(ps, "@(ConvertFrom-Json") {
		t.Fatalf("minimize PS must not wrap ConvertFrom-Json in @(...) due to PowerShell 5.1 nested-array quirk")
	}
	for _, want := range []string{"HWND_NOTOPMOST", "ShowWindowAsync(hWnd, 6)", "@('Fusion360','Autodesk Fusion'", "AdskIdentityManager", "'chrome'", "'msedge'"} {
		if !strings.Contains(ps, want) {
			t.Fatalf("minimize PS missing %q", want)
		}
	}
}

func TestKioskURLMatchingAndCDPDriftRestore(t *testing.T) {
	if !kioskURLMatches("https://build-2-1.tail3786ed.ts.net:9443", "https://build-2-1.tail3786ed.ts.net:9443/") {
		t.Fatalf("expected trailing-slash equivalence")
	}
	if kioskURLMatches("about:blank", "https://assembler.dialtone.earth/loopclimber") {
		t.Fatalf("about:blank must not match")
	}
	if kioskURLMatches("https://google.com/", "https://assembler.dialtone.earth/loopclimber") {
		t.Fatalf("different host must not match")
	}
	if kioskURLMatches("https://assembler.dialtone.earth/other", "https://assembler.dialtone.earth/loopclimber") {
		t.Fatalf("different path must not match")
	}
	if !isAuthFlowURL("https://amr.tools/login?next=%2Fparts") || !isAuthFlowURL("https://accounts.google.com/o/oauth2/v2/auth") {
		t.Fatalf("expected login/OAuth URLs to pause URL drift navigation")
	}
	if isAuthFlowURL("https://amr.tools/parts") || isAuthFlowURL("https://amr.tools/sim/cnc") {
		t.Fatalf("app URLs must not be treated as auth flow")
	}

	// Start real loopback mock CDP server whose tab drifted to http://127.0.0.1:5174/
	// and verify ensureKioskURLAndFullscreen navigates it back to spec.URL.
	port, calls, mu, closeFn := startMockCDP(t)
	defer closeFn()

	spec := &KioskSpec{
		Name:         "monitor-1",
		URL:          "https://assembler.dialtone.earth/loopclimber",
		MonitorIndex: 1,
		DebugPort:    port,
		EnforceURL:   true,
	}
	mon := MonitorInfo{Index: 1, DeviceName: `\\.\DISPLAY1`, X: -6144, Y: 0, Width: 2048, Height: 1280}
	args := buildKioskBrowserArgs(spec, mon)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--remote-debugging-port=") {
		t.Fatalf("expected --remote-debugging-port when DebugPort>0: %v", args)
	}

	info, err := ensureKioskURLAndFullscreen(spec)
	if err != nil {
		t.Fatalf("ensureKioskURLAndFullscreen: %v", err)
	}
	if info["cdp_checked"] != true || info["url_matches"] != false || info["navigated"] != true {
		t.Fatalf("unexpected CDP drift result: %+v", info)
	}
	mu.Lock()
	called := strings.Join(*calls, ",")
	mu.Unlock()
	if !strings.Contains(called, "Page.navigate") {
		t.Fatalf("expected Page.navigate CDP call, got %s", called)
	}
}

func TestMatchWindowToMonitorAndWallConfig(t *testing.T) {
	monitors := []MonitorInfo{
		{DeviceName: `\\.\DISPLAY1`, X: -6144, Y: 0, Width: 2048, Height: 1280},
		{DeviceName: `\\.\DISPLAY3`, X: -4096, Y: 0, Width: 2048, Height: 1280},
		{DeviceName: `\\.\DISPLAY2`, X: -2048, Y: 0, Width: 2048, Height: 1280},
		{DeviceName: `\\.\DISPLAY4`, Primary: true, X: 0, Y: 0, Width: 2560, Height: 1440},
	}
	m1, err := matchWindowToMonitor(-6140, 0, 2040, 1280, monitors)
	if err != nil || m1.Index != 1 || m1.DeviceName != `\\.\DISPLAY1` {
		t.Fatalf("expected monitor 1, got %+v err=%v", m1, err)
	}
	m3, err := matchWindowToMonitor(-2048, 0, 2048, 1280, monitors)
	if err != nil || m3.Index != 3 || m3.DeviceName != `\\.\DISPLAY2` {
		t.Fatalf("expected monitor 3, got %+v err=%v", m3, err)
	}

	sec, err := parseWallIntervalSec("5s", 5)
	if err != nil || sec != 5 {
		t.Fatalf("parseWallIntervalSec(5s) = %d, %v", sec, err)
	}
	if _, err := parseWallIntervalSec("1s", 5); err == nil {
		t.Fatalf("expected error for 1s wall interval")
	}

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	cfg := defaultWallConfig()
	if err := saveWallConfig(cfg); err != nil {
		t.Fatalf("saveWallConfig: %v", err)
	}
	loaded, err := loadWallConfig()
	if err != nil || loaded.IntervalSec != 5 || loaded.EnsureEverySec != 30 || loaded.TaskName != defaultKioskWallTaskName {
		t.Fatalf("unexpected wall config: %+v err=%v", loaded, err)
	}

	wallPS := buildWindowsWallInstallPS(loaded, `C:\Users\timca\.dialtone\bin\dialtone.exe`, `C:\Users\timca\.dialtone\autoscreen\kiosks\wall-watchdog.cmd`, "timca")
	for _, want := range []string{"DialtoneAutoscreenWall", "ExecutionTimeLimit (New-TimeSpan -Days 0)", "MultipleInstances IgnoreNew", "Start-ScheduledTask", "conhost.exe"} {
		if !strings.Contains(wallPS, want) {
			t.Fatalf("wall install PS missing %q", want)
		}
	}

	var out, errBuf bytes.Buffer
	if code := Run([]string{"kiosk", "minimize"}, &out, &errBuf); code != 0 {
		t.Fatalf("kiosk minimize exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"Fusion360"`) {
		t.Fatalf("kiosk minimize output missing Fusion360 default: %s", out.String())
	}
}
