package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	pluginName    = "autoscreen"
	pluginVersion = "0.4.5"
	pluginRuntime = "go"
)

var (
	buildTargets = []string{
		"darwin/arm64",
		"linux/amd64",
		"linux/arm64",
		"windows/amd64",
	}
	verifierFiles = []string{
		"cli_test.go",
		"kiosk_test.go",
		"selftest.go",
	}
)

const usageText = `usage: dialtone autoscreen <command> [flags]

Monitor control commands (pass --node build-1 or --node legion-metal [--admin] from any peer):
  monitors [--node PEER] [--admin] [--json]
                           List all physical displays sorted left-to-right (Index 1 = leftmost)
  kiosk install --name NAME --url URL --monitor N [--interval 10m] [--debug-port PORT] [--minimize-apps LIST] [--close-profile SUBSTR] [--node PEER] [--admin]
                           Pin fullscreen kiosk URL to monitor N (left-to-right), auto-start on restart + repeating watchdog daemon
  kiosk ensure [--name NAME | --all] [--url URL] [--monitor N] [--minimize-apps LIST] [--force-restart] [--node PEER] [--admin]
                           Ensure kiosk browser(s) are alive, fullscreen on target monitor(s), on target URL, and keep suppressed apps minimized
  kiosk wall [--install] [--interval 5s] [--ensure-every 30s] [--minimize-apps Fusion360,...] [--once] [--node PEER] [--admin]
                           Run or install the persistent multi-monitor kiosk wall + Fusion suppressor watchdog daemon (DialtoneAutoscreenWall)
  kiosk watch [--name NAME | --all] [--interval 10m] [--ensure-every 30s] [--minimize-apps LIST] [--once]
                           Run foreground/daemon kiosk watchdog loop checking every --interval
  kiosk capture [--install] [--relaunch] [--interval 5s] [--minimize-apps LIST] [--node PEER] [--admin]
                           Inspect currently open Chrome/Edge windows across monitors (and optionally pin them + install wall watchdog)
  kiosk minimize [--apps Fusion360,Autodesk Fusion,AdskIdentityManager] [--node PEER] [--admin]
                           Immediately clear TOPMOST and minimize visible windows for suppressed apps (e.g. Autodesk Fusion)
  kiosk status [--name NAME] [--node PEER] [--admin]
                           Inspect kiosk specs, live PIDs, CDP URLs, monitor bounds, wall watchdog, and suppressed apps
  kiosk shot [--name NAME] [--monitor N] [--out FILE.png] [--node PEER] [--admin]
                           Capture PNG screenshot of monitor N (transfers over Dialtone blob with --node)
  kiosk stop|uninstall [--name NAME | --all] [--node PEER] [--admin]
                           Stop kiosk browser(s) (and uninstall auto-start/watchdog/wall daemon on uninstall)
  ensure [--node PEER] [--url URL] [--port 9222] [--fullscreen]
                           Ensure Chrome DevTools is running on the physical monitor (Session 1)
  open <url> [--node PEER] [--match SUBSTR] [--fullscreen] [--hard] [--port 9222]
                           Open or navigate the monitor browser to URL (alias: goto)
  reload [--node PEER] [--hard] [--match SUBSTR] [--port 9222]
                           Reload the active monitor tab
  shot [--out FILE.png] [--node PEER] [--match SUBSTR] [--full-page] [--port 9222]
                           Capture a PNG screenshot of the monitor browser (blob transfer for --node)
  view [--node PEER] [--out FILE.png] [--image LOCAL.png] [--match SUBSTR] [--port 9222]
                           Capture a monitor screenshot over Dialtone blob and display it fullscreen locally
  tabs [--node PEER] [--port 9222]
                           List open page tabs on the monitor browser
  window [--node PEER] [--match SUBSTR] [--port 9222]
                           Report monitor window bounds, state, and viewport dimensions
  fullscreen [--node PEER] [--match SUBSTR] [--port 9222]
                           Bring the monitor browser window to the front in fullscreen mode
  front [--node PEER] [--match SUBSTR] [--port 9222]
                           Bring the monitor browser window to the front maximized
  eval <js> [--node PEER] [--match SUBSTR] [--port 9222]
                           Evaluate JavaScript in the monitor tab and print JSON result
  click (--x X --y Y | --selector CSS) [--node PEER] [--match SUBSTR] [--port 9222]
                           Click a CSS pixel coordinate or DOM selector on the monitor tab
  type <text> [--selector CSS] [--enter] [--node PEER] [--match SUBSTR] [--port 9222]
                           Insert text into the focused element or CSS selector on the monitor tab
  key <Key> [--node PEER] [--match SUBSTR] [--port 9222]
                           Dispatch a keyboard key event (Enter, Escape, Tab, F11, ...)
  displays [--node PEER] [--url URL] [--fullscreen] [--account EMAIL] [--task NAME] [--dry-run]
                           Place fullscreen Chrome across all physical Windows displays (timcash/autoscreen)
  windows [--node PEER] [--pid PID]
                           List visible Windows desktop windows via Win32 EnumWindows

macOS desktop diagnostics & remediation (pass --node rosie from any peer over metal):
  macos popups [--node PEER] [--json]
                           Diagnose active dialogs, broken keychains, Chrome remote-debug callers, and LaunchAgents
  macos dialogs [--node PEER] [--json]
                           List visible macOS modal dialogs/sheets (SecurityAgent, Chrome, CoreServicesUIAgent)
  macos dismiss --app <APP> [--button Cancel] [--node PEER] [--json]
                           Dismiss a visible modal dialog on macOS
  macos keychain <status|repair> [--dry-run] [--node PEER] [--json]
                           Inspect or repair broken macOS user keychains (e.g. deleted temp sign keychain)
  macos chrome-debug <status|disable> [--restart-chrome] [--node PEER] [--json]
                           Inspect Chrome remote-debugging callers or disable remote debugging in Local State
  macos shot [--out FILE.png] [--node PEER]
                           Capture full macOS desktop screenshot and transfer back over Dialtone blob

iOS & Xcode control commands (pass --node rosie from any Linux/Windows/macOS peer):
  ios devices [--node PEER]
                           List connected physical iPhones (devicectl) and iOS Simulators (simctl)
  ios install --project DIR [--scheme Dialtone] [--app PATH] [--device auto|sim|UDID] [--node PEER]
                           Build and install .app onto connected iPhone or Simulator
  ios launch <bundle-id> [--url URL] [--args ARGS] [--device auto|sim|UDID] [--node PEER]
                           Launch iOS app or open deep-link (e.g. dialtone://pair?...)
  ios shot [--out FILE.png] [--device auto|sim|UDID] [--node PEER]
                           Capture PNG screenshot from iPhone/Simulator over Dialtone blob
  ios tap --x X --y Y [--device auto|sim|UDID] [--node PEER]
                           Tap coordinates on Simulator or iPhone Mirroring window
  ios type <text> [--enter] [--device auto|sim|UDID] [--node PEER]
                           Type text into Simulator or iPhone Mirroring window
  ios swipe --x1 X1 --y1 Y1 --x2 X2 --y2 Y2 [--device auto|sim|UDID] [--node PEER]
                           Swipe gesture on Simulator or iPhone Mirroring window
  ios logs <bundle-id> [--last 2m] [--lines 80] [--device auto|sim|UDID] [--node PEER]
                           Read recent OSLog output from Simulator or connected iPhone
  xcode <status|build|test|archive|testflight> --project DIR [--node PEER]
                           Control Xcode builds, XCTests, archives, and TestFlight releases over metal

Plugin commands:
  logs [--host H] [--plugin P] [--user U] [--level L] [--kind K] [--sort S] [--q TEXT] [--json]
                           Lazy-query structured install/error/event logs from dialtone.earth
  status [--json]          Print plugin identity and runtime state
  test [--json] [--offline] [--runs N] [--api <url>]
                           Run Mode B hermetic self-test (dialtone.plugin.test.v1)
  doctor [--json] [--api <url>]
                           Check daemon verification and env isolation
  auth <status|help>       Provider-neutral non-secret auth status
  version                  Print plugin name and version
  help                     Show this help

Repo commands (./autoscreen.sh <command>):
  install                  Download Go and wrapped runtime dependencies
  lint                     Run gofmt, go vet, and wrapped runtime checks
  format                   Format sources
  build [--all]            Build CGO_ENABLED=0 binaries + .sha256 into dist/
  deploy --local           Build host binary and install via dialtone plugin install
  share                    Share installed plugin via dialtone plugin share
  test [--repo] [--list] [--filter <re>]
                           Run Mode A Go tests in cli_test.go (records logs/)
  clean                    Remove dist/ artifacts (retains logs/)
`

func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprint(stdout, usageText)
		return 0
	}
	switch args[0] {
	case "version", "--version", "-V":
		_, _ = fmt.Fprintf(stdout, "dialtone %s %s\n", pluginName, pluginVersion)
		return 0
	case "logs":
		return runLogsCmd(args[1:], stdout, stderr)
	case "auth":
		return runAuth(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "test":
		return dispatchTest(args[1:], stdout, stderr)
	case "install":
		return runRepoInstall(stdout, stderr)
	case "lint":
		return runRepoLint(stdout, stderr)
	case "format":
		return runRepoFormat(stdout, stderr)
	case "build":
		return runRepoBuild(args[1:], stdout, stderr)
	case "deploy":
		return runRepoDeploy(args[1:], stdout, stderr)
	case "share":
		return runRepoShare(stdout, stderr)
	case "clean":
		return runRepoClean(stdout, stderr)
	default:
		if isAutoscreenAction(args[0]) {
			return runAutoscreenAction(args[0], args[1:], stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "dialtone %s: unknown command %q\n", pluginName, args[0])
		return 2
	}
}

func dispatchTest(args []string, stdout, stderr io.Writer) int {
	if os.Getenv("DIALTONE_PLUGIN_NAME") != "" {
		return runSelfTest(args, stdout, stderr)
	}
	wantRepo, wantSelf := false, false
	for _, a := range args {
		switch a {
		case "--repo", "--list", "--filter":
			wantRepo = true
		case "--self", "--offline", "--api", "--runs", "--json":
			wantSelf = true
		}
		if strings.HasPrefix(a, "--filter=") {
			wantRepo = true
		}
		if strings.HasPrefix(a, "--api=") || strings.HasPrefix(a, "--runs=") {
			wantSelf = true
		}
	}
	if wantSelf && !wantRepo {
		return runSelfTest(args, stdout, stderr)
	}
	if wantRepo {
		return runRepoTests(args, stdout, stderr)
	}
	if _, err := findRepoRoot(); err == nil {
		return runRepoTests(args, stdout, stderr)
	}
	return runSelfTest(args, stdout, stderr)
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "cli.go")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not inside a plugin repository")
		}
		dir = parent
	}
}

func runRepoInstall(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	cmd := exec.Command("go", "mod", "download")
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func runRepoFormat(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	cmd := exec.Command("gofmt", "-w", ".")
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func runRepoLint(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	out, err := exec.Command("gofmt", "-l", root).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		_, _ = fmt.Fprintf(stderr, "gofmt failed: %s\n", string(out))
		return 1
	}
	vet := exec.Command("go", "vet", "./...")
	vet.Dir = root
	vet.Stdout = stdout
	vet.Stderr = stderr
	if err := vet.Run(); err != nil {
		return 1
	}
	return 0
}

func runRepoBuild(args []string, stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	buildAll := false
	for _, a := range args {
		if a == "--all" {
			buildAll = true
		}
	}
	targets := []string{runtime.GOOS + "/" + runtime.GOARCH}
	if buildAll {
		targets = buildTargets
	}
	outDir := filepath.Join(root, "dist")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return 1
	}
	for _, t := range targets {
		parts := strings.Split(t, "/")
		if len(parts) != 2 {
			return 1
		}
		ext := ""
		if parts[0] == "windows" {
			ext = ".exe"
		}
		binName := fmt.Sprintf("dialtone-%s-%s-%s%s", pluginName, parts[0], parts[1], ext)
		binPath := filepath.Join(outDir, binName)
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", binPath, ".")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+parts[0], "GOARCH="+parts[1])
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			return 1
		}
		sum, err := sha256File(binPath)
		if err != nil {
			return 1
		}
		_ = os.WriteFile(binPath+".sha256", []byte(fmt.Sprintf("%s  %s\n", sum, binName)), 0o644)
		_, _ = fmt.Fprintf(stdout, "built %s (sha256:%s)\n", binName, sum)
	}
	return 0
}

func runRepoDeploy(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "--local" {
		_, _ = fmt.Fprintln(stderr, "usage: deploy --local")
		return 2
	}
	if code := runRepoBuild(nil, stdout, stderr); code != 0 {
		return code
	}
	root, err := findRepoRoot()
	if err != nil {
		return 1
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	binPath := filepath.Join(root, "dist", fmt.Sprintf("dialtone-%s-%s-%s%s", pluginName, runtime.GOOS, runtime.GOARCH, ext))
	cmd := exec.Command(dialtoneBinPath(), "plugin", "install", pluginName, "--file", binPath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func runRepoShare(stdout, stderr io.Writer) int {
	cmd := exec.Command(dialtoneBinPath(), "plugin", "share", pluginName)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func runRepoClean(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		return 1
	}
	if err := os.RemoveAll(filepath.Join(root, "dist")); err != nil {
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "removed dist/ (logs/ retained)")
	return 0
}

func dialtoneBinPath() string {
	home, _ := os.UserHomeDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	if home != "" {
		cand := filepath.Join(home, ".dialtone", "bin", "dialtone"+ext)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "dialtone"
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
