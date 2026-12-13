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
	"sort"
	"strings"
	"time"
)

type macKeychainEntry struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

type macKeychainStatus struct {
	DefaultKeychain   string             `json:"default_keychain"`
	DefaultExists     bool               `json:"default_exists"`
	SearchList        []macKeychainEntry `json:"search_list"`
	KeychainFiles     []string           `json:"keychain_files"`
	LoginExists       bool               `json:"login_exists"`
	RecoveryCandidate string             `json:"recovery_candidate,omitempty"`
	Broken            bool               `json:"broken"`
	Problems          []string           `json:"problems,omitempty"`
}

type macChromeCaller struct {
	PID     string `json:"pid"`
	PPID    string `json:"ppid"`
	Started string `json:"started"`
	Role    string `json:"role"`
	Cwd     string `json:"cwd,omitempty"`
	Command string `json:"command"`
}

type macDevToolsPort struct {
	Profile string `json:"profile"`
	Port    string `json:"port"`
	WSPath  string `json:"ws_path,omitempty"`
}

type macChromeDebugStatus struct {
	LocalStatePath        string            `json:"local_state_path"`
	RemoteDebuggingOn     bool              `json:"remote_debugging_user_enabled"`
	ActivePortFiles       []macDevToolsPort `json:"active_port_files,omitempty"`
	ListeningDebugSockets []string          `json:"listening_debug_sockets,omitempty"`
	EstablishedClients    []string          `json:"established_clients,omitempty"`
	MainChromePIDs        []string          `json:"main_chrome_pids,omitempty"`
	SuspectedCallers      []macChromeCaller `json:"suspected_callers,omitempty"`
	Problems              []string          `json:"problems,omitempty"`
}

type macDialogWindow struct {
	App        string   `json:"app"`
	WindowType string   `json:"window_type"`
	Title      string   `json:"title"`
	Text       string   `json:"text,omitempty"`
	Buttons    []string `json:"buttons,omitempty"`
}

type macPopupsReport struct {
	Host            string               `json:"host"`
	Timestamp       string               `json:"timestamp"`
	Dialogs         []macDialogWindow    `json:"dialogs"`
	DialogNote      string               `json:"dialog_note,omitempty"`
	Keychain        macKeychainStatus    `json:"keychain"`
	ChromeDebug     macChromeDebugStatus `json:"chrome_debug"`
	LaunchAgents    []string             `json:"launch_agents,omitempty"`
	Crontab         []string             `json:"crontab,omitempty"`
	Findings        []string             `json:"findings"`
	RecommendedCmds []string             `json:"recommended_cmds,omitempty"`
}

const macOSUsage = `usage: dialtone autoscreen macos <subcommand> [flags]

macOS desktop diagnostics & remediation (pass --node rosie from any peer over Dialtone):
  popups [--node PEER] [--json]
                           Full diagnostic report: active dialogs, keychain health, Chrome remote-debug callers, LaunchAgents
  dialogs [--node PEER] [--json]
                           Inspect visible macOS modal dialogs / sheets (SecurityAgent, Chrome, CoreServicesUIAgent)
  dismiss --app <APP> [--button Cancel] [--node PEER] [--json]
                           Dismiss a visible modal dialog on macOS (e.g. SecurityAgent or "Google Chrome")
  keychain status [--node PEER] [--json]
                           Inspect macOS user default-keychain, search list, and broken/missing keychain files
  keychain repair [--dry-run] [--node PEER] [--json]
                           Restore login.keychain-db from backup if needed and prune deleted temp keychains
  chrome-debug status [--node PEER] [--json]
                           Inspect Chrome remote-debugging preference, DevToolsActivePort, port 9222, and attaching callers
  chrome-debug disable [--restart-chrome] [--node PEER] [--json]
                           Disable devtools.remote_debugging.user-enabled in Chrome Local State (with backup)
  shot [--out FILE.png] [--node PEER]
                           Capture full macOS desktop screenshot and transfer back over Dialtone blob
`

func cmdMacOS(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprint(stdout, macOSUsage)
		return 0
	}
	if runtime.GOOS != "darwin" {
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen macos: requires macOS (current OS: %s); pass --node rosie to run on a Mac peer\n", runtime.GOOS)
		return 1
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "popups", "diagnose", "doctor":
		return cmdMacPopups(rest, stdout, stderr)
	case "dialogs", "alerts":
		return cmdMacDialogs(rest, stdout, stderr)
	case "dismiss":
		return cmdMacDismiss(rest, stdout, stderr)
	case "keychain":
		return cmdMacKeychain(rest, stdout, stderr)
	case "chrome-debug", "chrome":
		return cmdMacChromeDebug(rest, stdout, stderr)
	case "shot", "screenshot":
		return cmdMacShot(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen macos: unknown subcommand %q\n\n%s", sub, macOSUsage)
		return 2
	}
}

func runShellCapture(timeout time.Duration, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return strings.TrimSpace(out.String()), err
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		return strings.TrimSpace(out.String()), fmt.Errorf("command timed out after %s", timeout)
	}
}

func parseQuotedKeychainLines(raw string) []string {
	var paths []string
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		s = strings.Trim(s, `"`)
		if s != "" && strings.HasPrefix(s, "/") {
			paths = append(paths, s)
		}
	}
	return paths
}

func diagnoseKeychainState(defaultRaw, listRaw, keychainsDir string) macKeychainStatus {
	st := macKeychainStatus{}
	defPaths := parseQuotedKeychainLines(defaultRaw)
	if len(defPaths) > 0 {
		st.DefaultKeychain = defPaths[0]
		if _, err := os.Stat(st.DefaultKeychain); err == nil {
			st.DefaultExists = true
		}
	}
	for _, p := range parseQuotedKeychainLines(listRaw) {
		_, err := os.Stat(p)
		st.SearchList = append(st.SearchList, macKeychainEntry{Path: p, Exists: err == nil})
	}

	var renamedBackups []string
	if entries, err := os.ReadDir(keychainsDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".keychain-db") || strings.HasSuffix(name, ".keychain") {
				st.KeychainFiles = append(st.KeychainFiles, name)
				if name == "login.keychain-db" {
					st.LoginExists = true
				}
				if strings.HasPrefix(name, "login_renamed_") && strings.HasSuffix(name, ".keychain-db") {
					renamedBackups = append(renamedBackups, filepath.Join(keychainsDir, name))
				}
			}
		}
		sort.Strings(st.KeychainFiles)
	}
	if len(renamedBackups) > 0 {
		sort.Slice(renamedBackups, func(i, j int) bool {
			si, _ := os.Stat(renamedBackups[i])
			sj, _ := os.Stat(renamedBackups[j])
			if si != nil && sj != nil && !si.ModTime().Equal(sj.ModTime()) {
				return si.ModTime().After(sj.ModTime())
			}
			return renamedBackups[i] > renamedBackups[j]
		})
		st.RecoveryCandidate = renamedBackups[0]
	}

	if st.DefaultKeychain == "" {
		st.Broken = true
		st.Problems = append(st.Problems, "No default user keychain configured.")
	} else if !st.DefaultExists {
		st.Broken = true
		st.Problems = append(st.Problems, fmt.Sprintf("Default user keychain does not exist on disk: %s", st.DefaultKeychain))
	}
	for _, entry := range st.SearchList {
		if !entry.Exists {
			st.Broken = true
			st.Problems = append(st.Problems, fmt.Sprintf("Keychain search list references missing file: %s", entry.Path))
		}
	}
	if !st.LoginExists {
		st.Broken = true
		if st.RecoveryCandidate != "" {
			st.Problems = append(st.Problems, fmt.Sprintf("login.keychain-db is missing (newest backup available: %s)", filepath.Base(st.RecoveryCandidate)))
		} else {
			st.Problems = append(st.Problems, "login.keychain-db is missing in ~/Library/Keychains/")
		}
	}
	return st
}

func collectKeychainStatus() macKeychainStatus {
	home, _ := os.UserHomeDir()
	kcDir := filepath.Join(home, "Library", "Keychains")
	defOut, _ := runShellCapture(5*time.Second, "security", "default-keychain", "-d", "user")
	listOut, _ := runShellCapture(5*time.Second, "security", "list-keychains", "-d", "user")
	return diagnoseKeychainState(defOut, listOut, kcDir)
}

func cmdMacKeychain(args []string, stdout, stderr io.Writer) int {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(args[0])
		rest = args[1:]
	}
	switch sub {
	case "status":
		fs := flag.NewFlagSet("macos keychain status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(reorderFlags(rest, map[string]bool{"json": true})); err != nil {
			return 2
		}
		st := collectKeychainStatus()
		if *asJSON {
			return printJSON(stdout, st)
		}
		_, _ = fmt.Fprintf(stdout, "default_keychain: %s (exists=%v)\n", st.DefaultKeychain, st.DefaultExists)
		for _, s := range st.SearchList {
			_, _ = fmt.Fprintf(stdout, "search_list:      %s (exists=%v)\n", s.Path, s.Exists)
		}
		_, _ = fmt.Fprintf(stdout, "login_exists:     %v\n", st.LoginExists)
		if st.RecoveryCandidate != "" {
			_, _ = fmt.Fprintf(stdout, "recovery_backup:  %s\n", st.RecoveryCandidate)
		}
		if st.Broken {
			for _, p := range st.Problems {
				_, _ = fmt.Fprintf(stdout, "PROBLEM:          %s\n", p)
			}
		} else {
			_, _ = fmt.Fprintln(stdout, "STATUS:           HEALTHY")
		}
		return 0

	case "repair", "fix":
		fs := flag.NewFlagSet("macos keychain repair", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dryRun := fs.Bool("dry-run", false, "preview repair without modifying keychains")
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(reorderFlags(rest, map[string]bool{"dry-run": true, "json": true})); err != nil {
			return 2
		}
		before := collectKeychainStatus()
		home, _ := os.UserHomeDir()
		loginPath := filepath.Join(home, "Library", "Keychains", "login.keychain-db")
		var actions []string

		if !before.LoginExists && before.RecoveryCandidate != "" {
			actions = append(actions, fmt.Sprintf("copy %s -> %s", before.RecoveryCandidate, loginPath))
			if !*dryRun {
				data, err := os.ReadFile(before.RecoveryCandidate)
				if err != nil {
					_, _ = fmt.Fprintf(stderr, "read backup keychain failed: %v\n", err)
					return 1
				}
				if err := os.WriteFile(loginPath, data, 0o600); err != nil {
					_, _ = fmt.Fprintf(stderr, "write login.keychain-db failed: %v\n", err)
					return 1
				}
			}
		}

		// Keep only existing user keychains + login.keychain-db (never keep deleted temp sign keychains).
		keep := []string{loginPath}
		seen := map[string]bool{loginPath: true}
		for _, entry := range before.SearchList {
			if entry.Exists && !seen[entry.Path] && !strings.HasPrefix(entry.Path, "/Library/Keychains/") {
				seen[entry.Path] = true
				keep = append(keep, entry.Path)
			}
		}
		actions = append(actions, "security list-keychains -d user -s "+strings.Join(keep, " "))
		actions = append(actions, "security default-keychain -d user -s "+loginPath)

		if !*dryRun {
			if _, err := os.Stat(loginPath); err != nil {
				_, _ = fmt.Fprintf(stderr, "login.keychain-db still missing and no recovery backup found at %s\n", loginPath)
				return 1
			}
			listArgs := append([]string{"list-keychains", "-d", "user", "-s"}, keep...)
			if out, err := runShellCapture(5*time.Second, "security", listArgs...); err != nil {
				_, _ = fmt.Fprintf(stderr, "security list-keychains failed: %v (%s)\n", err, out)
				return 1
			}
			if out, err := runShellCapture(5*time.Second, "security", "default-keychain", "-d", "user", "-s", loginPath); err != nil {
				_, _ = fmt.Fprintf(stderr, "security default-keychain failed: %v (%s)\n", err, out)
				return 1
			}
			emitPluginEvent("info", "event", "MACOS_KEYCHAIN_REPAIR",
				fmt.Sprintf("Repaired macOS user keychain (was %s -> now %s)", before.DefaultKeychain, loginPath),
				strings.Join(actions, "; "))
		}
		after := collectKeychainStatus()
		res := map[string]any{
			"ok":      !after.Broken || *dryRun,
			"dry_run": *dryRun,
			"actions": actions,
			"before":  before,
			"after":   after,
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		for _, a := range actions {
			prefix := "APPLIED"
			if *dryRun {
				prefix = "DRY-RUN"
			}
			_, _ = fmt.Fprintf(stdout, "[%s] %s\n", prefix, a)
		}
		_, _ = fmt.Fprintf(stdout, "after default_keychain=%s broken=%v\n", after.DefaultKeychain, after.Broken)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen macos keychain: unknown subcommand %q (use status or repair)\n", sub)
		return 2
	}
}

func readChromeRemoteDebuggingFlag(localStatePath string) (bool, error) {
	raw, err := os.ReadFile(localStatePath)
	if err != nil {
		return false, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, err
	}
	dt, _ := doc["devtools"].(map[string]any)
	rd, _ := dt["remote_debugging"].(map[string]any)
	enabled, _ := rd["user-enabled"].(bool)
	return enabled, nil
}

func disableChromeRemoteDebuggingInFile(localStatePath string) (wasEnabled bool, backupPath string, err error) {
	raw, err := os.ReadFile(localStatePath)
	if err != nil {
		return false, "", err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, "", err
	}
	dt, ok := doc["devtools"].(map[string]any)
	if !ok || dt == nil {
		dt = map[string]any{}
		doc["devtools"] = dt
	}
	rd, ok := dt["remote_debugging"].(map[string]any)
	if !ok || rd == nil {
		rd = map[string]any{}
		dt["remote_debugging"] = rd
	}
	wasEnabled, _ = rd["user-enabled"].(bool)
	rd["user-enabled"] = false

	backupPath = fmt.Sprintf("%s.bak-%d", localStatePath, time.Now().Unix())
	if err := os.WriteFile(backupPath, raw, 0o600); err != nil {
		return wasEnabled, "", err
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		return wasEnabled, backupPath, err
	}
	tmp := localStatePath + ".tmp"
	if err := os.WriteFile(tmp, updated, 0o600); err != nil {
		return wasEnabled, backupPath, err
	}
	if err := os.Rename(tmp, localStatePath); err != nil {
		_ = os.Remove(tmp)
		return wasEnabled, backupPath, err
	}
	return wasEnabled, backupPath, nil
}

func classifyChromeDebugCaller(cmd string) string {
	low := strings.ToLower(cmd)
	switch {
	case strings.Contains(low, "--require-browser-access"):
		return "chatgpt-codex-browser-access"
	case strings.Contains(low, "codex-app-tools") || (strings.Contains(low, "chatgpt.app") && strings.Contains(low, "cua_node")):
		return "chatgpt-codex-cua"
	case strings.Contains(low, "skycomputeruseservice") || strings.Contains(low, "codex computer use"):
		return "codex-computer-use"
	case strings.Contains(low, "chrome-devtools-mcp") || strings.Contains(low, "playwright") || strings.Contains(low, "puppeteer"):
		return "browser-automation-mcp"
	case strings.Contains(low, "antigravity helper"):
		return "antigravity-helper"
	case strings.Contains(low, "assembler") && (strings.Contains(low, "chrome-profile") || strings.Contains(low, "bin/assembler")):
		return "assembler-chrome"
	default:
		return ""
	}
}

func collectChromeDebugStatus() macChromeDebugStatus {
	home, _ := os.UserHomeDir()
	localState := filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "Local State")
	st := macChromeDebugStatus{LocalStatePath: localState}
	if on, err := readChromeRemoteDebuggingFlag(localState); err == nil {
		st.RemoteDebuggingOn = on
	}

	// Scan default Chrome and cached isolated profiles for DevToolsActivePort.
	candidates := []string{
		filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "DevToolsActivePort"),
	}
	if matches, err := filepath.Glob(filepath.Join(home, "Library", "Caches", "*", "chrome-profile", "DevToolsActivePort")); err == nil {
		candidates = append(candidates, matches...)
	}
	for _, p := range candidates {
		if raw, err := os.ReadFile(p); err == nil {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			entry := macDevToolsPort{Profile: filepath.Dir(p)}
			if len(lines) > 0 {
				entry.Port = strings.TrimSpace(lines[0])
			}
			if len(lines) > 1 {
				entry.WSPath = strings.TrimSpace(lines[1])
			}
			st.ActivePortFiles = append(st.ActivePortFiles, entry)
		}
	}

	// Inspect port 9222 sockets (listen + established)
	if out, err := runShellCapture(5*time.Second, "lsof", "-nP", "-iTCP:9222"); err == nil && out != "" {
		for _, line := range strings.Split(out, "\n")[1:] {
			ln := strings.TrimSpace(line)
			if ln == "" {
				continue
			}
			if strings.Contains(ln, "(LISTEN)") {
				st.ListeningDebugSockets = append(st.ListeningDebugSockets, ln)
			} else {
				st.EstablishedClients = append(st.EstablishedClients, ln)
			}
		}
	}

	// Inspect processes for main Chrome instances and suspected remote-debug callers.
	if psOut, err := runShellCapture(5*time.Second, "ps", "-eo", "pid=,ppid=,lstart=,command="); err == nil {
		for _, line := range strings.Split(psOut, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 8 {
				continue
			}
			pid := fields[0]
			ppid := fields[1]
			started := strings.Join(fields[2:7], " ")
			cmd := strings.Join(fields[7:], " ")
			if strings.Contains(cmd, "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome") {
				label := pid
				if strings.Contains(cmd, "--user-data-dir=") {
					label += " (isolated profile)"
				} else {
					label += " (personal default profile)"
				}
				st.MainChromePIDs = append(st.MainChromePIDs, label)
			}
			if role := classifyChromeDebugCaller(cmd); role != "" {
				shortCmd := cmd
				if len(shortCmd) > 220 {
					shortCmd = shortCmd[:220] + "..."
				}
				cwd := ""
				if lout, err := runShellCapture(2*time.Second, "lsof", "-a", "-d", "cwd", "-Fn", "-p", pid); err == nil {
					for _, l := range strings.Split(lout, "\n") {
						if strings.HasPrefix(l, "n/") {
							cwd = strings.TrimPrefix(l, "n")
							break
						}
					}
				}
				st.SuspectedCallers = append(st.SuspectedCallers, macChromeCaller{
					PID:     pid,
					PPID:    ppid,
					Started: started,
					Role:    role,
					Cwd:     cwd,
					Command: shortCmd,
				})
			}
		}
	}

	if st.RemoteDebuggingOn {
		st.Problems = append(st.Problems, "Chrome personal profile has remote debugging enabled (devtools.remote_debugging.user-enabled=true); any local tool connecting to 127.0.0.1:9222 triggers Chrome's full-control consent modal.")
	}
	if len(st.ListeningDebugSockets) > 0 && len(st.SuspectedCallers) > 0 {
		st.Problems = append(st.Problems, fmt.Sprintf("Chrome is listening on 127.0.0.1:9222 while %d local agent/automation process(es) are running.", len(st.SuspectedCallers)))
	}
	return st
}

func cmdMacChromeDebug(args []string, stdout, stderr io.Writer) int {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(args[0])
		rest = args[1:]
	}
	switch sub {
	case "status":
		fs := flag.NewFlagSet("macos chrome-debug status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(reorderFlags(rest, map[string]bool{"json": true})); err != nil {
			return 2
		}
		st := collectChromeDebugStatus()
		if *asJSON {
			return printJSON(stdout, st)
		}
		_, _ = fmt.Fprintf(stdout, "remote_debugging_user_enabled: %v\n", st.RemoteDebuggingOn)
		for _, p := range st.ActivePortFiles {
			_, _ = fmt.Fprintf(stdout, "devtools_active_port:          port=%s profile=%s\n", p.Port, p.Profile)
		}
		for _, l := range st.ListeningDebugSockets {
			_, _ = fmt.Fprintf(stdout, "listening_9222:                %s\n", l)
		}
		for _, c := range st.SuspectedCallers {
			_, _ = fmt.Fprintf(stdout, "caller [%s] pid=%s started=%q cwd=%s\n  cmd=%s\n", c.Role, c.PID, c.Started, c.Cwd, c.Command)
		}
		for _, p := range st.Problems {
			_, _ = fmt.Fprintf(stdout, "PROBLEM: %s\n", p)
		}
		return 0

	case "disable", "off":
		fs := flag.NewFlagSet("macos chrome-debug disable", flag.ContinueOnError)
		fs.SetOutput(stderr)
		restartChrome := fs.Bool("restart-chrome", false, "gracefully quit & reopen Google Chrome so the change takes effect immediately")
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(reorderFlags(rest, map[string]bool{"restart-chrome": true, "json": true})); err != nil {
			return 2
		}
		home, _ := os.UserHomeDir()
		localState := filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "Local State")
		activePort := filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "DevToolsActivePort")
		wasOn, bak, err := disableChromeRemoteDebuggingInFile(localState)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "disable Chrome remote debugging failed: %v\n", err)
			return 1
		}
		restarted := false
		if *restartChrome {
			_, _ = runShellCapture(8*time.Second, "osascript", "-e", `tell application "Google Chrome" to quit`)
			time.Sleep(1500 * time.Millisecond)
			// Re-write Local State after graceful quit in case Chrome flushed old in-memory prefs on exit.
			_, _, _ = disableChromeRemoteDebuggingInFile(localState)
			_ = os.Remove(activePort)
			_, _ = runShellCapture(5*time.Second, "open", "-a", "Google Chrome")
			restarted = true
		}
		emitPluginEvent("info", "event", "MACOS_CHROME_DEBUG_DISABLED",
			fmt.Sprintf("Disabled Chrome remote debugging (was=%v restarted=%v)", wasOn, restarted), bak)
		res := map[string]any{
			"ok":               true,
			"was_enabled":      wasOn,
			"backup_path":      bak,
			"restarted_chrome": restarted,
			"note":             "If Chrome was not restarted, click 'Turn off in settings' on the Chrome dialog or visit chrome://inspect/#remote-debugging (or re-run with --restart-chrome).",
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		_, _ = fmt.Fprintf(stdout, "Chrome remote debugging disabled (was_enabled=%v, backup=%s, restarted=%v)\n", wasOn, bak, restarted)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen macos chrome-debug: unknown subcommand %q (use status or disable)\n", sub)
		return 2
	}
}

func collectVisibleDialogs() ([]macDialogWindow, string) {
	script := `
set outLines to {}
tell application "System Events"
	set targetApps to {"SecurityAgent", "Google Chrome", "CoreServicesUIAgent", "UserNotificationCenter", "Keychain Access"}
	repeat with appName in targetApps
		if exists process appName then
			tell process appName
				repeat with w in windows
					set wTitle to ""
					try
						set wTitle to name of w
					end try
					set txtList to {}
					try
						repeat with st in static texts of w
							set v to value of st
							if v is not missing value and v is not "" then set end of txtList to (v as text)
						end repeat
					end try
					set btnList to {}
					try
						repeat with b in buttons of w
							set bn to name of b
							if bn is not missing value and bn is not "" then set end of btnList to (bn as text)
						end repeat
					end try
					if (count of btnList) > 0 or appName is "SecurityAgent" then
						set AppleScript's text item delimiters to " | "
						set lineOut to (appName as text) & tab & "window" & tab & wTitle & tab & (txtList as text) & tab & (btnList as text)
						set end of outLines to lineOut
					end if
					try
						repeat with sh in sheets of w
							set shTxt to {}
							repeat with st in static texts of sh
								set v to value of st
								if v is not missing value and v is not "" then set end of shTxt to (v as text)
							end repeat
							set shBtns to {}
							repeat with b in buttons of sh
								set bn to name of b
								if bn is not missing value and bn is not "" then set end of shBtns to (bn as text)
							end repeat
							set AppleScript's text item delimiters to " | "
							set lineOut to (appName as text) & tab & "sheet" & tab & wTitle & tab & (shTxt as text) & tab & (shBtns as text)
							set end of outLines to lineOut
						end repeat
					end try
				end repeat
			end tell
		end if
	end repeat
end tell
set AppleScript's text item delimiters to linefeed
return outLines as text
`
	out, err := runShellCapture(8*time.Second, "osascript", "-e", script)
	if err != nil {
		return nil, fmt.Sprintf("System Events inspection unavailable (%v; may require Accessibility permission on macOS)", err)
	}
	var dialogs []macDialogWindow
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		var btns []string
		for _, b := range strings.Split(parts[4], " | ") {
			if tb := strings.TrimSpace(b); tb != "" {
				btns = append(btns, tb)
			}
		}
		dialogs = append(dialogs, macDialogWindow{
			App:        strings.TrimSpace(parts[0]),
			WindowType: strings.TrimSpace(parts[1]),
			Title:      strings.TrimSpace(parts[2]),
			Text:       strings.TrimSpace(parts[3]),
			Buttons:    btns,
		})
	}
	return dialogs, ""
}

func cmdMacDialogs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("macos dialogs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true})); err != nil {
		return 2
	}
	dialogs, note := collectVisibleDialogs()
	if *asJSON {
		return printJSON(stdout, map[string]any{"dialogs": dialogs, "note": note})
	}
	if note != "" {
		_, _ = fmt.Fprintf(stdout, "note: %s\n", note)
	}
	if len(dialogs) == 0 {
		_, _ = fmt.Fprintln(stdout, "No visible modal dialogs detected.")
		return 0
	}
	for _, d := range dialogs {
		_, _ = fmt.Fprintf(stdout, "[%s %s] title=%q buttons=%v\n  text=%s\n", d.App, d.WindowType, d.Title, d.Buttons, d.Text)
	}
	return 0
}

func cmdMacDismiss(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("macos dismiss", flag.ContinueOnError)
	fs.SetOutput(stderr)
	appName := fs.String("app", "SecurityAgent", "macOS process name owning the dialog")
	button := fs.String("button", "Cancel", "button title to click (falls back to Escape)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true})); err != nil {
		return 2
	}
	safeApp := strings.ReplaceAll(*appName, `"`, "")
	safeBtn := strings.ReplaceAll(*button, `"`, "")
	script := fmt.Sprintf(`
tell application "System Events"
	if not (exists process "%s") then return "NOT_RUNNING"
	tell process "%s"
		if (count of windows) is 0 then return "NO_WINDOWS"
		try
			click button "%s" of window 1
			return "CLICKED_WINDOW_BUTTON"
		on error
			try
				click button "%s" of sheet 1 of window 1
				return "CLICKED_SHEET_BUTTON"
			on error
				key code 53
				return "SENT_ESCAPE"
			end try
		end try
	end tell
end tell
`, safeApp, safeApp, safeBtn, safeBtn)
	out, err := runShellCapture(8*time.Second, "osascript", "-e", script)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dismiss dialog failed: %v (%s)\n", err, out)
		return 1
	}
	emitPluginEvent("info", "event", "MACOS_DIALOG_DISMISSED",
		fmt.Sprintf("Dismissed dialog on %s (button=%s result=%s)", safeApp, safeBtn, out), "")
	if *asJSON {
		return printJSON(stdout, map[string]any{"ok": true, "app": safeApp, "button": safeBtn, "result": out})
	}
	_, _ = fmt.Fprintf(stdout, "dismiss app=%s button=%s result=%s\n", safeApp, safeBtn, out)
	return 0
}

func cmdMacShot(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("macos shot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "macos-shot.png", "output PNG path")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
	}
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil && filepath.Dir(*outPath) != "." {
		_, _ = fmt.Fprintf(stderr, "create dir failed: %v\n", err)
		return 1
	}
	if out, err := runShellCapture(10*time.Second, "screencapture", "-x", *outPath); err != nil {
		_, _ = fmt.Fprintf(stderr, "screencapture failed: %v (%s)\n", err, out)
		return 1
	}
	fi, _ := os.Stat(*outPath)
	size := int64(0)
	if fi != nil {
		size = fi.Size()
	}
	_, _ = fmt.Fprintf(stdout, "captured %s (%d bytes)\n", *outPath, size)
	return 0
}

func cmdMacPopups(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("macos popups", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true})); err != nil {
		return 2
	}
	home, _ := os.UserHomeDir()
	report := macPopupsReport{
		Host:        pluginHostName(),
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
		Keychain:    collectKeychainStatus(),
		ChromeDebug: collectChromeDebugStatus(),
	}
	report.Dialogs, report.DialogNote = collectVisibleDialogs()

	if entries, err := os.ReadDir(filepath.Join(home, "Library", "LaunchAgents")); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".plist") {
				report.LaunchAgents = append(report.LaunchAgents, e.Name())
			}
		}
		sort.Strings(report.LaunchAgents)
	}
	if cronOut, err := runShellCapture(4*time.Second, "crontab", "-l"); err == nil && cronOut != "" {
		for _, ln := range strings.Split(cronOut, "\n") {
			if t := strings.TrimSpace(ln); t != "" && !strings.HasPrefix(t, "#") {
				report.Crontab = append(report.Crontab, t)
			}
		}
	}

	if report.Keychain.Broken {
		report.Findings = append(report.Findings, report.Keychain.Problems...)
		report.RecommendedCmds = append(report.RecommendedCmds, "dialtone autoscreen macos keychain repair --node "+report.Host)
	}
	if len(report.ChromeDebug.Problems) > 0 {
		report.Findings = append(report.Findings, report.ChromeDebug.Problems...)
		report.RecommendedCmds = append(report.RecommendedCmds, "dialtone autoscreen macos chrome-debug disable --node "+report.Host)
	}
	if len(report.Findings) == 0 {
		report.Findings = append(report.Findings, "No broken keychains or active Chrome remote-debugging pop-up causes detected.")
	}

	emitPluginEvent("info", "event", "MACOS_POPUPS_DIAG",
		fmt.Sprintf("macOS popups check on %s: keychain_broken=%v chrome_remote_debug=%v callers=%d dialogs=%d",
			report.Host, report.Keychain.Broken, report.ChromeDebug.RemoteDebuggingOn, len(report.ChromeDebug.SuspectedCallers), len(report.Dialogs)),
		strings.Join(report.Findings, " | "))

	if *asJSON {
		return printJSON(stdout, report)
	}
	_, _ = fmt.Fprintf(stdout, "=== MACOS POPUPS REPORT (%s @ %s) ===\n", report.Host, report.Timestamp)
	_, _ = fmt.Fprintf(stdout, "Keychain:     default=%s (exists=%v) broken=%v\n", report.Keychain.DefaultKeychain, report.Keychain.DefaultExists, report.Keychain.Broken)
	_, _ = fmt.Fprintf(stdout, "Chrome Debug: user-enabled=%v listening_9222=%d callers=%d\n",
		report.ChromeDebug.RemoteDebuggingOn, len(report.ChromeDebug.ListeningDebugSockets), len(report.ChromeDebug.SuspectedCallers))
	for _, c := range report.ChromeDebug.SuspectedCallers {
		_, _ = fmt.Fprintf(stdout, "  - caller [%s] pid=%s started=%q cwd=%s\n", c.Role, c.PID, c.Started, c.Cwd)
	}
	if len(report.Dialogs) > 0 {
		_, _ = fmt.Fprintf(stdout, "Visible Dialogs (%d):\n", len(report.Dialogs))
		for _, d := range report.Dialogs {
			_, _ = fmt.Fprintf(stdout, "  - [%s] %q buttons=%v text=%s\n", d.App, d.Title, d.Buttons, d.Text)
		}
	} else if report.DialogNote != "" {
		_, _ = fmt.Fprintf(stdout, "Dialogs:      %s\n", report.DialogNote)
	}
	_, _ = fmt.Fprintln(stdout, "Findings:")
	for _, f := range report.Findings {
		_, _ = fmt.Fprintf(stdout, "  * %s\n", f)
	}
	if len(report.RecommendedCmds) > 0 {
		_, _ = fmt.Fprintln(stdout, "Recommended Fixes:")
		for _, c := range report.RecommendedCmds {
			_, _ = fmt.Fprintf(stdout, "  $ %s\n", c)
		}
	}
	return 0
}
