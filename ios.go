package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type iosPhysicalDevice struct {
	Name          string `json:"name"`
	Identifier    string `json:"identifier"`
	UDID          string `json:"udid,omitempty"`
	Model         string `json:"model"`
	OSVersion     string `json:"os_version"`
	State         string `json:"state"`
	PairingState  string `json:"pairing_state,omitempty"`
	DeveloperMode string `json:"developer_mode,omitempty"`
	DDIAvailable  bool   `json:"ddi_available"`
}

type iosSimulatorDevice struct {
	Name      string `json:"name"`
	UDID      string `json:"udid"`
	State     string `json:"state"`
	Runtime   string `json:"runtime"`
	Available bool   `json:"available"`
}

type iosDeviceInventory struct {
	OK         bool                 `json:"ok"`
	HostOS     string               `json:"host_os"`
	Xcode      string               `json:"xcode,omitempty"`
	Physical   []iosPhysicalDevice  `json:"physical"`
	Simulators []iosSimulatorDevice `json:"simulators"`
}

func cmdIOS(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprint(stdout, `usage: dialtone autoscreen ios <subcommand> [flags]

Subcommands (pass --node rosie from any Linux/Windows/macOS machine):
  devices [--node PEER]                                List physical iPhones (devicectl) + iOS Simulators (simctl)
  install --project DIR [--scheme Dialtone] [--app PATH] [--device auto|sim|UDID] [--node PEER]
                                                       Build (if needed) and install app onto iPhone or Simulator
  launch <bundle-id> [--url URL] [--args ARGS] [--device auto|sim|UDID] [--node PEER]
                                                       Launch app or open deep link (e.g. dialtone://pair?...)
  shot [--out FILE.png] [--device auto|sim|UDID] [--node PEER]
                                                       Capture PNG screenshot from iPhone/Simulator (transferred via blob)
  tap --x X --y Y [--device auto|sim|UDID] [--node PEER]
                                                       Tap point (X,Y) relative to Simulator or iPhone Mirroring window
  type <text> [--enter] [--device auto|sim|UDID] [--node PEER]
                                                       Type text into active Simulator or iPhone Mirroring window
  swipe --x1 X1 --y1 Y1 --x2 X2 --y2 Y2 [--device auto|sim|UDID] [--node PEER]
                                                       Swipe gesture on Simulator or iPhone Mirroring window
  logs <bundle-id> [--last 2m] [--lines 80] [--device auto|sim|UDID] [--node PEER]
                                                       Read recent OSLog entries for an installed iOS app
`)
		return 0
	}
	if runtime.GOOS != "darwin" {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen ios %s requires macOS (pass --node rosie to run remotely on macOS)\n", args[0])
		return 1
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "devices", "list", "ls":
		return cmdIOSDevices(stdout, stderr)
	case "install":
		return cmdIOSInstall(rest, stdout, stderr)
	case "launch", "open":
		return cmdIOSLaunch(rest, stdout, stderr)
	case "shot", "screenshot":
		return cmdIOSShot(rest, stdout, stderr)
	case "tap", "click":
		return cmdIOSTap(rest, stdout, stderr)
	case "type":
		return cmdIOSType(rest, stdout, stderr)
	case "swipe":
		return cmdIOSSwipe(rest, stdout, stderr)
	case "logs", "log":
		return cmdIOSLogs(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen ios: unknown subcommand %q\n", sub)
		return 2
	}
}

func cmdXcode(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprint(stdout, `usage: dialtone autoscreen xcode <subcommand> [flags]

Subcommands (pass --node rosie from any peer on metal):
  status [--node PEER]                                 Show Xcode version, SDKs, and device inventory
  build --project DIR [--scheme Dialtone] [--configuration Debug] [--destination DEST] [--node PEER]
                                                       Build Xcode project for Simulator or iOS device
  test --project DIR [--scheme Dialtone] [--destination DEST] [--node PEER]
                                                       Run DialtoneKit Swift tests (if present) + Xcode XCTests
  archive --project DIR [--scheme Dialtone] [--build-number N] [--version V] [--node PEER]
                                                       Build Release generic/platform=iOS Dialtone.xcarchive
  testflight --project DIR [--scheme Dialtone] [--build-number N] [--version V] [--apply|--dry-run] [--node PEER]
                                                       Archive and upload to TestFlight (dry-run unless --apply)
`)
		return 0
	}
	sub := args[0]
	rest := args[1:]

	// Allow dry-run plan preview even off macOS for hermetic tests.
	if sub == "testflight" && runtime.GOOS != "darwin" {
		return cmdXcodeTestFlight(rest, stdout, stderr)
	}
	if runtime.GOOS != "darwin" {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen xcode %s requires macOS (pass --node rosie to run remotely on macOS)\n", sub)
		return 1
	}

	switch sub {
	case "status":
		inv, _ := queryIOSInventory()
		return printJSON(stdout, inv)
	case "build":
		return cmdXcodeBuildOrTest("build", rest, stdout, stderr)
	case "test":
		return cmdXcodeBuildOrTest("test", rest, stdout, stderr)
	case "archive":
		return cmdXcodeArchive(rest, stdout, stderr)
	case "testflight":
		return cmdXcodeTestFlight(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen xcode: unknown subcommand %q\n", sub)
		return 2
	}
}

func parseDevicectlJSON(raw []byte) []iosPhysicalDevice {
	var doc struct {
		Result struct {
			Devices []struct {
				Identifier           string `json:"identifier"`
				ConnectionProperties struct {
					PairingState string `json:"pairingState"`
					TunnelState  string `json:"tunnelState"`
				} `json:"connectionProperties"`
				DeviceProperties struct {
					Name                 string `json:"name"`
					OSVersionNumber      string `json:"osVersionNumber"`
					DeveloperModeStatus  string `json:"developerModeStatus"`
					DDIServicesAvailable bool   `json:"ddiServicesAvailable"`
					BootedFromSnapshot   bool   `json:"bootedFromSnapshot"`
				} `json:"deviceProperties"`
				HardwareProperties struct {
					MarketingName string `json:"marketingName"`
					ProductType   string `json:"productType"`
					UDID          string `json:"udid"`
				} `json:"hardwareProperties"`
			} `json:"devices"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	out := make([]iosPhysicalDevice, 0, len(doc.Result.Devices))
	for _, d := range doc.Result.Devices {
		model := d.HardwareProperties.MarketingName
		if model == "" {
			model = d.HardwareProperties.ProductType
		}
		state := d.ConnectionProperties.TunnelState
		if state == "" {
			state = d.ConnectionProperties.PairingState
		}
		if state == "connected" && !d.DeviceProperties.DDIServicesAvailable {
			state = "connected (no DDI)"
		}
		out = append(out, iosPhysicalDevice{
			Name:          d.DeviceProperties.Name,
			Identifier:    d.Identifier,
			UDID:          d.HardwareProperties.UDID,
			Model:         model,
			OSVersion:     d.DeviceProperties.OSVersionNumber,
			State:         state,
			PairingState:  d.ConnectionProperties.PairingState,
			DeveloperMode: d.DeviceProperties.DeveloperModeStatus,
			DDIAvailable:  d.DeviceProperties.DDIServicesAvailable,
		})
	}
	return out
}

func parseSimctlJSON(raw []byte) []iosSimulatorDevice {
	var doc struct {
		Devices map[string][]struct {
			Name        string `json:"name"`
			UDID        string `json:"udid"`
			State       string `json:"state"`
			IsAvailable bool   `json:"isAvailable"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	out := make([]iosSimulatorDevice, 0)
	for rt, list := range doc.Devices {
		if !strings.Contains(rt, "iOS") {
			continue
		}
		shortRT := rt
		if idx := strings.LastIndex(rt, "."); idx >= 0 {
			shortRT = rt[idx+1:]
		}
		for _, d := range list {
			if !d.IsAvailable || !strings.Contains(d.Name, "iPhone") {
				continue
			}
			out = append(out, iosSimulatorDevice{
				Name:      d.Name,
				UDID:      d.UDID,
				State:     d.State,
				Runtime:   shortRT,
				Available: d.IsAvailable,
			})
		}
	}
	return out
}

func queryIOSInventory() (iosDeviceInventory, error) {
	inv := iosDeviceInventory{
		OK:         true,
		HostOS:     runtime.GOOS + "/" + runtime.GOARCH,
		Physical:   []iosPhysicalDevice{},
		Simulators: []iosSimulatorDevice{},
	}
	if out, err := exec.Command("xcodebuild", "-version").CombinedOutput(); err == nil {
		inv.Xcode = strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", " · ")
	}
	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("dt-devicectl-%d.json", time.Now().UnixNano()))
	defer os.Remove(tmpFile)
	if err := exec.Command("xcrun", "devicectl", "list", "devices", "--json-output", tmpFile).Run(); err == nil {
		if raw, rerr := os.ReadFile(tmpFile); rerr == nil {
			inv.Physical = parseDevicectlJSON(raw)
		}
	}
	if simOut, err := exec.Command("xcrun", "simctl", "list", "devices", "available", "-j").Output(); err == nil {
		inv.Simulators = parseSimctlJSON(simOut)
	}
	return inv, nil
}

func resolveIOSTarget(preferred string) (kind string, id string, label string, err error) {
	inv, _ := queryIOSInventory()
	pref := strings.TrimSpace(preferred)

	// Explicit physical device match
	if pref != "" && pref != "auto" && pref != "sim" && pref != "simulator" {
		for _, p := range inv.Physical {
			if strings.EqualFold(p.Identifier, pref) || strings.EqualFold(p.UDID, pref) || strings.EqualFold(p.Name, pref) {
				return "physical", p.Identifier, p.Name, nil
			}
		}
		for _, s := range inv.Simulators {
			if strings.EqualFold(s.UDID, pref) || strings.EqualFold(s.Name, pref) {
				return "simulator", s.UDID, s.Name, nil
			}
		}
		return "", "", "", fmt.Errorf("iOS target %q not found in devicectl or simctl", pref)
	}

	// Auto prefers a connected physical device with DDI ready, otherwise booted iPhone simulator.
	if pref == "" || pref == "auto" {
		for _, p := range inv.Physical {
			if p.DDIAvailable {
				return "physical", p.Identifier, p.Name, nil
			}
		}
	}

	for _, s := range inv.Simulators {
		if strings.EqualFold(s.State, "Booted") {
			return "simulator", s.UDID, s.Name, nil
		}
	}
	if len(inv.Simulators) > 0 {
		s := inv.Simulators[0]
		_ = exec.Command("xcrun", "simctl", "boot", s.UDID).Run()
		_ = exec.Command("xcrun", "simctl", "bootstatus", s.UDID, "-b").Run()
		return "simulator", s.UDID, s.Name, nil
	}
	return "", "", "", fmt.Errorf("no connected DDI-ready iPhone or available iOS Simulator found")
}

func resolveXcodeProject(projectDir string) (iosDir, xcodeproj string, err error) {
	dir := strings.TrimSpace(projectDir)
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	if strings.HasSuffix(abs, ".xcodeproj") {
		return filepath.Dir(abs), abs, nil
	}
	for _, candidateDir := range []string{abs, filepath.Join(abs, "ios")} {
		matches, _ := filepath.Glob(filepath.Join(candidateDir, "*.xcodeproj"))
		if len(matches) > 0 {
			return candidateDir, matches[0], nil
		}
	}
	return "", "", fmt.Errorf("no .xcodeproj found under %s", abs)
}

func cmdIOSDevices(stdout, stderr io.Writer) int {
	inv, err := queryIOSInventory()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, inv)
}

func cmdIOSInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Path to repo or ios/ directory containing .xcodeproj")
	appPath := fs.String("app", "", "Optional prebuilt .app path (skips xcodebuild)")
	scheme := fs.String("scheme", "Dialtone", "Xcode scheme")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}

	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	builtApp := strings.TrimSpace(*appPath)
	if builtApp == "" {
		iosDir, xcodeproj, perr := resolveXcodeProject(*project)
		if perr != nil {
			_, _ = fmt.Fprintln(stderr, perr)
			return 1
		}
		derived := filepath.Join(iosDir, "build", "autoscreen-derived")
		dest := "platform=iOS Simulator,id=" + id
		productSub := "Debug-iphonesimulator"
		buildArgs := []string{
			"-project", xcodeproj,
			"-scheme", *scheme,
			"-configuration", "Debug",
			"-destination", dest,
			"-derivedDataPath", derived,
			"ONLY_ACTIVE_ARCH=YES",
		}
		if kind == "physical" {
			buildArgs = []string{
				"-project", xcodeproj,
				"-scheme", *scheme,
				"-configuration", "Debug",
				"-destination", "generic/platform=iOS",
				"-derivedDataPath", derived,
				"-allowProvisioningUpdates",
			}
			productSub = "Debug-iphoneos"
		} else {
			buildArgs = append(buildArgs, "CODE_SIGNING_ALLOWED=NO")
		}
		buildArgs = append(buildArgs, "build")
		cmd := exec.Command("xcodebuild", buildArgs...)
		cmd.Dir = iosDir
		var buildOut bytes.Buffer
		cmd.Stdout = &buildOut
		cmd.Stderr = &buildOut
		if err := cmd.Run(); err != nil {
			_, _ = fmt.Fprintf(stderr, "xcodebuild failed: %v\n%s\n", err, tailLines(buildOut.String(), 40))
			return 1
		}
		builtApp = filepath.Join(derived, "Build", "Products", productSub, *scheme+".app")
	}

	var installCmd *exec.Cmd
	if kind == "physical" {
		installCmd = exec.Command("xcrun", "devicectl", "device", "install", "app", "--device", id, builtApp)
	} else {
		installCmd = exec.Command("xcrun", "simctl", "install", id, builtApp)
	}
	if out, err := installCmd.CombinedOutput(); err != nil {
		_, _ = fmt.Fprintf(stderr, "install on %s (%s) failed: %v\n%s\n", label, kind, err, strings.TrimSpace(string(out)))
		return 1
	}

	return printJSON(stdout, map[string]any{
		"ok":     true,
		"kind":   kind,
		"device": id,
		"label":  label,
		"app":    builtApp,
	})
}

func cmdIOSLaunch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios launch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	urlStr := fs.String("url", "", "Optional deep link URL (e.g. dialtone://pair?...)")
	launchArgs := fs.String("args", "", "Optional space-separated launch arguments (e.g. '--demo --tests --dark')")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	bundleID := "earth.dialtone.tasks"
	if fs.NArg() > 0 {
		bundleID = strings.TrimSpace(fs.Arg(0))
	}

	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	var out []byte
	if kind == "physical" {
		if strings.TrimSpace(*urlStr) != "" {
			out, err = exec.Command("xcrun", "devicectl", "device", "process", "launch", "--device", id, "--payload-url", strings.TrimSpace(*urlStr), bundleID).CombinedOutput()
		} else {
			cmdArgs := []string{"devicectl", "device", "process", "launch", "--device", id, bundleID}
			if extra := strings.Fields(*launchArgs); len(extra) > 0 {
				cmdArgs = append(cmdArgs, extra...)
			}
			out, err = exec.Command("xcrun", cmdArgs...).CombinedOutput()
		}
	} else {
		if strings.TrimSpace(*urlStr) != "" {
			out, err = exec.Command("xcrun", "simctl", "openurl", id, strings.TrimSpace(*urlStr)).CombinedOutput()
		} else {
			_ = exec.Command("xcrun", "simctl", "terminate", id, bundleID).Run()
			cmdArgs := []string{"simctl", "launch", id, bundleID}
			if extra := strings.Fields(*launchArgs); len(extra) > 0 {
				cmdArgs = append(cmdArgs, extra...)
			}
			out, err = exec.Command("xcrun", cmdArgs...).CombinedOutput()
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "launch on %s (%s) failed: %v\n%s\n", label, kind, err, strings.TrimSpace(string(out)))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":        true,
		"kind":      kind,
		"device":    id,
		"label":     label,
		"bundle_id": bundleID,
		"url":       strings.TrimSpace(*urlStr),
		"output":    strings.TrimSpace(string(out)),
	})
}

func cmdIOSShot(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios shot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "ios-shot.png", "Output PNG file path")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}

	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if dir := filepath.Dir(*outPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}

	if kind == "simulator" {
		if out, err := exec.Command("xcrun", "simctl", "io", id, "screenshot", *outPath).CombinedOutput(); err != nil {
			_, _ = fmt.Fprintf(stderr, "simctl screenshot failed: %v (%s)\n", err, strings.TrimSpace(string(out)))
			return 1
		}
	} else {
		// Physical iPhone screenshot: try iPhone Mirroring window via Quartz + screencapture -l <wid>
		widOut, err := exec.Command("python3", "-c", `
import Quartz
for w in Quartz.CGWindowListCopyWindowInfo(Quartz.kCGWindowListOptionOnScreenOnly, Quartz.kCGNullWindowID):
    owner = str(w.get('kCGWindowOwnerName', ''))
    if 'iPhone Mirroring' in owner:
        print(int(w.get('kCGWindowNumber', 0)))
        break
`).Output()
		wid := strings.TrimSpace(string(widOut))
		if err != nil || wid == "" || wid == "0" {
			_, _ = fmt.Fprintf(stderr, "physical iPhone screenshot requires iPhone Mirroring open on macOS (or pass --device sim for Simulator)\n")
			return 1
		}
		if out, err := exec.Command("screencapture", "-x", "-o", "-l", wid, *outPath).CombinedOutput(); err != nil {
			_, _ = fmt.Fprintf(stderr, "screencapture failed: %v (%s)\n", err, strings.TrimSpace(string(out)))
			return 1
		}
	}

	info, err := os.Stat(*outPath)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":     true,
		"kind":   kind,
		"device": id,
		"label":  label,
		"out":    *outPath,
		"bytes":  info.Size(),
	})
}

func targetWindowOwner(kind string) string {
	if kind == "physical" {
		return "iPhone Mirroring"
	}
	return "Simulator"
}

func cmdIOSTap(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios tap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	x := fs.Float64("x", 0, "X coordinate inside Simulator / iPhone Mirroring window")
	y := fs.Float64("y", 0, "Y coordinate inside Simulator / iPhone Mirroring window")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	owner := targetWindowOwner(kind)
	py := `
import sys, time, Quartz
owner, rx, ry = sys.argv[1], float(sys.argv[2]), float(sys.argv[3])
bounds = None
for w in Quartz.CGWindowListCopyWindowInfo(Quartz.kCGWindowListOptionOnScreenOnly, Quartz.kCGNullWindowID):
    if owner in str(w.get('kCGWindowOwnerName', '')) and int(w.get('kCGWindowLayer', 0)) == 0:
        b = w.get('kCGWindowBounds', {})
        if b.get('Width', 0) > 100 and b.get('Height', 0) > 100:
            bounds = b
            break
if not bounds:
    sys.stderr.write(f"window not found on screen for {owner}\n")
    sys.exit(1)
pt = (bounds['X'] + rx, bounds['Y'] + ry)
for ev_type in (Quartz.kCGEventLeftMouseDown, Quartz.kCGEventLeftMouseUp):
    ev = Quartz.CGEventCreateMouseEvent(None, ev_type, pt, Quartz.kCGMouseButtonLeft)
    Quartz.CGEventPost(Quartz.kCGHIDEventTap, ev)
    time.sleep(0.05)
print(f"{pt[0]:.1f},{pt[1]:.1f}")
`
	out, err := exec.Command("python3", "-c", py, owner, strconv.FormatFloat(*x, 'f', 1, 64), strconv.FormatFloat(*y, 'f', 1, 64)).CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tap on %s (%s) failed: %v (%s)\n", owner, label, err, strings.TrimSpace(string(out)))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":     true,
		"kind":   kind,
		"device": id,
		"window": owner,
		"point":  strings.TrimSpace(string(out)),
	})
}

func cmdIOSType(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios type", flag.ContinueOnError)
	fs.SetOutput(stderr)
	enter := fs.Bool("enter", false, "Press Return after typing")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"enter": true})); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: dialtone autoscreen ios type <text> [--enter]")
		return 2
	}
	text := strings.Join(fs.Args(), " ")
	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	owner := targetWindowOwner(kind)
	escaped := strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`)
	script := fmt.Sprintf(`tell application "%s" to activate
delay 0.15
tell application "System Events"
  keystroke "%s"
`, owner, escaped)
	if *enter {
		script += "  key code 36\n"
	}
	script += "end tell\n"
	if out, err := exec.Command("osascript", "-e", script).CombinedOutput(); err != nil {
		_, _ = fmt.Fprintf(stderr, "type into %s (%s) failed: %v (%s)\n", owner, label, err, strings.TrimSpace(string(out)))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":     true,
		"kind":   kind,
		"device": id,
		"window": owner,
		"chars":  len(text),
		"enter":  *enter,
	})
}

func cmdIOSSwipe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios swipe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	x1 := fs.Float64("x1", 200, "Start X")
	y1 := fs.Float64("y1", 500, "Start Y")
	x2 := fs.Float64("x2", 200, "End X")
	y2 := fs.Float64("y2", 200, "End Y")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	kind, id, _, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	owner := targetWindowOwner(kind)
	py := `
import sys, time, Quartz
owner = sys.argv[1]
x1, y1, x2, y2 = [float(v) for v in sys.argv[2:6]]
bounds = None
for w in Quartz.CGWindowListCopyWindowInfo(Quartz.kCGWindowListOptionOnScreenOnly, Quartz.kCGNullWindowID):
    if owner in str(w.get('kCGWindowOwnerName', '')) and int(w.get('kCGWindowLayer', 0)) == 0:
        b = w.get('kCGWindowBounds', {})
        if b.get('Width', 0) > 100 and b.get('Height', 0) > 100:
            bounds = b
            break
if not bounds:
    sys.stderr.write(f"window not found on screen for {owner}\n")
    sys.exit(1)
p1 = (bounds['X'] + x1, bounds['Y'] + y1)
p2 = (bounds['X'] + x2, bounds['Y'] + y2)
Quartz.CGEventPost(Quartz.kCGHIDEventTap, Quartz.CGEventCreateMouseEvent(None, Quartz.kCGEventLeftMouseDown, p1, Quartz.kCGMouseButtonLeft))
steps = 12
for i in range(1, steps + 1):
    t = i / steps
    pt = (p1[0] + (p2[0] - p1[0]) * t, p1[1] + (p2[1] - p1[1]) * t)
    Quartz.CGEventPost(Quartz.kCGHIDEventTap, Quartz.CGEventCreateMouseEvent(None, Quartz.kCGEventLeftMouseDragged, pt, Quartz.kCGMouseButtonLeft))
    time.sleep(0.02)
Quartz.CGEventPost(Quartz.kCGHIDEventTap, Quartz.CGEventCreateMouseEvent(None, Quartz.kCGEventLeftMouseUp, p2, Quartz.kCGMouseButtonLeft))
print("ok")
`
	out, err := exec.Command("python3", "-c", py, owner,
		strconv.FormatFloat(*x1, 'f', 1, 64), strconv.FormatFloat(*y1, 'f', 1, 64),
		strconv.FormatFloat(*x2, 'f', 1, 64), strconv.FormatFloat(*y2, 'f', 1, 64)).CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "swipe failed: %v (%s)\n", err, strings.TrimSpace(string(out)))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":     true,
		"kind":   kind,
		"device": id,
		"window": owner,
	})
}

func cmdIOSLogs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ios logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	last := fs.String("last", "2m", "Log lookback duration (e.g. 2m, 10m)")
	lines := fs.Int("lines", 80, "Maximum lines to return")
	device := fs.String("device", "auto", "Target device: auto, sim, physical name, or UDID")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	bundleID := "earth.dialtone.tasks"
	if fs.NArg() > 0 {
		bundleID = strings.TrimSpace(fs.Arg(0))
	}
	kind, id, label, err := resolveIOSTarget(*device)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	var out []byte
	if kind == "simulator" {
		pred := fmt.Sprintf(`subsystem == "%s" OR process == "Dialtone"`, bundleID)
		out, err = exec.Command("xcrun", "simctl", "spawn", id, "log", "show", "--style", "compact", "--last", *last, "--predicate", pred).CombinedOutput()
	} else {
		out, err = exec.Command("xcrun", "devicectl", "device", "info", "processes", "--device", id).CombinedOutput()
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "logs query failed: %v (%s)\n", err, strings.TrimSpace(string(out)))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":        true,
		"kind":      kind,
		"device":    id,
		"label":     label,
		"bundle_id": bundleID,
		"logs":      tailLines(string(out), *lines),
	})
}

func cmdXcodeBuildOrTest(action string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("xcode "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Path to repo or ios/ directory")
	scheme := fs.String("scheme", "Dialtone", "Xcode scheme")
	config := fs.String("configuration", "Debug", "Xcode build configuration")
	dest := fs.String("destination", "", "Optional xcodebuild -destination override")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	iosDir, xcodeproj, err := resolveXcodeProject(*project)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	resolvedDest := strings.TrimSpace(*dest)
	if resolvedDest == "" {
		_, simID, _, rerr := resolveIOSTarget("sim")
		if rerr != nil {
			_, _ = fmt.Fprintln(stderr, rerr)
			return 1
		}
		resolvedDest = "platform=iOS Simulator,id=" + simID
	}

	started := time.Now()
	if action == "test" {
		kitDir := filepath.Join(iosDir, "DialtoneKit")
		if _, serr := os.Stat(filepath.Join(kitDir, "Package.swift")); serr == nil {
			kitCmd := exec.Command("swift", "test")
			kitCmd.Dir = kitDir
			if kout, kerr := kitCmd.CombinedOutput(); kerr != nil {
				_, _ = fmt.Fprintf(stderr, "DialtoneKit swift test failed: %v\n%s\n", kerr, tailLines(string(kout), 40))
				return 1
			}
		}
	}

	derived := filepath.Join(iosDir, "build", "sim-derived")
	cmd := exec.Command("xcodebuild",
		"-project", xcodeproj,
		"-scheme", *scheme,
		"-configuration", *config,
		"-destination", resolvedDest,
		"-derivedDataPath", derived,
		"ONLY_ACTIVE_ARCH=YES",
		"CODE_SIGNING_ALLOWED=NO",
		action,
	)
	cmd.Dir = iosDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "xcodebuild %s failed: %v\n%s\n", action, err, tailLines(string(out), 50))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":          true,
		"action":      action,
		"project":     xcodeproj,
		"scheme":      *scheme,
		"destination": resolvedDest,
		"duration_ms": time.Since(started).Milliseconds(),
		"tail":        tailLines(string(out), 15),
	})
}

func cmdXcodeArchive(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("xcode archive", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Path to repo or ios/ directory")
	scheme := fs.String("scheme", "Dialtone", "Xcode scheme")
	buildNum := fs.String("build-number", "", "CURRENT_PROJECT_VERSION override")
	version := fs.String("version", "", "MARKETING_VERSION override")
	if err := fs.Parse(reorderFlags(args, map[string]bool{})); err != nil {
		return 2
	}
	iosDir, xcodeproj, err := resolveXcodeProject(*project)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	archivePath := filepath.Join(iosDir, "build", *scheme+".xcarchive")
	_ = os.RemoveAll(archivePath)
	xcArgs := []string{
		"archive",
		"-project", xcodeproj,
		"-scheme", *scheme,
		"-configuration", "Release",
		"-destination", "generic/platform=iOS",
		"-archivePath", archivePath,
		"CODE_SIGN_STYLE=Automatic",
		"CODE_SIGN_IDENTITY=",
		"CODE_SIGNING_REQUIRED=NO",
		"CODE_SIGNING_ALLOWED=NO",
	}
	if strings.TrimSpace(*buildNum) != "" {
		xcArgs = append(xcArgs, "CURRENT_PROJECT_VERSION="+strings.TrimSpace(*buildNum))
	}
	if strings.TrimSpace(*version) != "" {
		xcArgs = append(xcArgs, "MARKETING_VERSION="+strings.TrimSpace(*version))
	}
	started := time.Now()
	cmd := exec.Command("xcodebuild", xcArgs...)
	cmd.Dir = iosDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "xcodebuild archive failed: %v\n%s\n", err, tailLines(string(out), 50))
		return 1
	}
	return printJSON(stdout, map[string]any{
		"ok":           true,
		"archive_path": archivePath,
		"scheme":       *scheme,
		"build_number": strings.TrimSpace(*buildNum),
		"version":      strings.TrimSpace(*version),
		"duration_ms":  time.Since(started).Milliseconds(),
	})
}

func cmdXcodeTestFlight(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("xcode testflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Path to repo or ios/ directory")
	scheme := fs.String("scheme", "Dialtone", "Xcode scheme")
	buildNum := fs.String("build-number", "", "CURRENT_PROJECT_VERSION override")
	version := fs.String("version", "", "MARKETING_VERSION override")
	apply := fs.Bool("apply", false, "Actually archive and upload to TestFlight (default: dry-run)")
	dryRun := fs.Bool("dry-run", false, "Print TestFlight plan without mutating")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"apply": true, "dry-run": true})); err != nil {
		return 2
	}
	iosDir, xcodeproj, err := resolveXcodeProject(*project)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	releaseScript := filepath.Join(iosDir, "scripts", "release.sh")
	if !*apply || *dryRun {
		return printJSON(stdout, map[string]any{
			"ok":             true,
			"dry_run":        true,
			"project":        xcodeproj,
			"scheme":         *scheme,
			"build_number":   strings.TrimSpace(*buildNum),
			"version":        strings.TrimSpace(*version),
			"release_script": releaseScript,
			"hint":           "Pass --apply (with ASC_KEY_PATH/ASC_KEY_ID/ASC_ISSUER_ID or dialtone.earth apple-asc vault lease) to archive & upload.",
		})
	}
	if runtime.GOOS != "darwin" {
		_, _ = fmt.Fprintln(stderr, "dialtone autoscreen xcode testflight --apply requires macOS (pass --node rosie)")
		return 1
	}
	scriptArgs := []string{"--apply"}
	if strings.TrimSpace(*buildNum) != "" {
		scriptArgs = append(scriptArgs, "--build-number", strings.TrimSpace(*buildNum))
	}
	if strings.TrimSpace(*version) != "" {
		scriptArgs = append(scriptArgs, "--version", strings.TrimSpace(*version))
	}
	cmd := exec.Command(releaseScript, scriptArgs...)
	cmd.Dir = iosDir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "TestFlight release failed: %v\n", err)
		return 1
	}
	return 0
}

func tailLines(s string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= maxLines {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(strings.Join(lines[len(lines)-maxLines:], "\n"))
}
