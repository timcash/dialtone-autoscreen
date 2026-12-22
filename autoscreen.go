package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func isAutoscreenAction(cmd string) bool {
	switch cmd {
	case "monitors", "kiosk", "ensure", "open", "goto", "reload", "shot", "view", "tabs", "window", "fullscreen", "front", "eval", "click", "type", "key", "displays", "windows", "ios", "xcode", "macos", "mac":
		return true
	default:
		return false
	}
}

func printJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return 0
}

func runAutoscreenAction(action string, args []string, stdout, stderr io.Writer) int {
	node, rest := extractNodeFlag(args)
	if action == "view" {
		return cmdView(node, rest, stdout, stderr)
	}
	if node != "" {
		return runOnRemoteNode(node, action, rest, stdout, stderr)
	}

	switch action {
	case "monitors":
		return cmdMonitors(rest, stdout, stderr)
	case "kiosk":
		return cmdKiosk(rest, stdout, stderr)
	case "ensure":
		return cmdEnsure(rest, stdout, stderr)
	case "open", "goto":
		return cmdOpen(rest, stdout, stderr)
	case "reload":
		return cmdReload(rest, stdout, stderr)
	case "shot":
		return cmdShot(rest, stdout, stderr)
	case "tabs":
		return cmdTabs(rest, stdout, stderr)
	case "window":
		return cmdWindow(rest, stdout, stderr)
	case "fullscreen":
		return cmdWindowState("fullscreen", rest, stdout, stderr)
	case "front":
		return cmdWindowState("maximized", rest, stdout, stderr)
	case "eval":
		return cmdEval(rest, stdout, stderr)
	case "click":
		return cmdClick(rest, stdout, stderr)
	case "type":
		return cmdType(rest, stdout, stderr)
	case "key":
		return cmdKey(rest, stdout, stderr)
	case "displays":
		return cmdDisplays(rest, stdout, stderr)
	case "windows":
		return cmdWindows(rest, stdout, stderr)
	case "ios":
		return cmdIOS(rest, stdout, stderr)
	case "xcode":
		return cmdXcode(rest, stdout, stderr)
	case "macos", "mac":
		return cmdMacOS(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "dialtone %s: unknown monitor action %q\n", pluginName, action)
		return 2
	}
}

// reorderFlags moves --flag / --flag=val tokens before positional arguments so
// Go's flag.FlagSet accepts natural CLI order such as `open http://... --fullscreen`.
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") {
				name := strings.TrimLeft(a, "-")
				if !boolFlags[name] && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

func cmdEnsure(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ensure", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	targetURL := fs.String("url", defaultMonitorURL, "URL to open on the physical monitor")
	profileDir := fs.String("profile-dir", "", "Chrome debug profile directory")
	taskName := fs.String("task", "Autoscreen-Monitor", "Interactive Windows Scheduled Task name")
	full := fs.Bool("fullscreen", false, "Set monitor window to fullscreen after launch")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"fullscreen": true})); err != nil {
		return 2
	}
	res, err := ensureMonitorBrowser(*port, *targetURL, *profileDir, *taskName)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if *full {
		_ = withCDPTab(*port, "", func(conn *cdpConn, tab *cdpTab) error {
			win, werr := cdpSetWindowState(conn, tab.ID, "fullscreen")
			if werr == nil {
				res["window"] = win
			}
			return werr
		})
	}
	return printJSON(stdout, res)
}

func cmdOpen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title to target")
	urlFlag := fs.String("url", "", "URL to navigate to")
	full := fs.Bool("fullscreen", false, "Make the monitor window fullscreen")
	hard := fs.Bool("hard", false, "Hard reload after navigation if already on URL")
	ensure := fs.Bool("ensure", true, "Launch Chrome on the physical monitor if DevTools is not running")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"fullscreen": true, "hard": true, "ensure": true})); err != nil {
		return 2
	}
	targetURL := strings.TrimSpace(*urlFlag)
	if targetURL == "" && fs.NArg() > 0 {
		targetURL = strings.TrimSpace(fs.Arg(0))
	}
	if targetURL == "" {
		targetURL = defaultMonitorURL
	}
	if *ensure {
		if _, err := cdpGetVersion(*port); err != nil {
			if _, lerr := ensureMonitorBrowser(*port, targetURL, "", "Autoscreen-Monitor"); lerr != nil {
				_, _ = fmt.Fprintln(stderr, lerr)
				return 1
			}
		}
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		_, _ = conn.Call("Page.enable", nil, 5*time.Second)
		if *hard && tab.URL == targetURL {
			if _, err := conn.Call("Page.reload", map[string]any{"ignoreCache": true}, 15*time.Second); err != nil {
				return err
			}
		} else {
			if _, err := conn.Call("Page.navigate", map[string]any{"url": targetURL}, 15*time.Second); err != nil {
				return err
			}
		}
		stateReq := ""
		if *full {
			stateReq = "fullscreen"
		}
		win, _ := cdpSetWindowState(conn, tab.ID, stateReq)
		out = map[string]any{
			"ok":         true,
			"tab_id":     tab.ID,
			"url":        targetURL,
			"fullscreen": *full,
			"window":     win,
		}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdReload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	hard := fs.Bool("hard", true, "Ignore browser cache")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		if _, err := conn.Call("Page.reload", map[string]any{"ignoreCache": *hard}, 15*time.Second); err != nil {
			return err
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "url": tab.URL, "hard": *hard}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdShot(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("shot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	outPath := fs.String("out", "autoscreen-shot.png", "Output image file path (.png or .jpg)")
	fullPage := fs.Bool("full-page", false, "Capture beyond viewport")
	format := fs.String("format", "png", "Screenshot format: png or jpeg")
	quality := fs.Int("quality", 90, "JPEG quality (1..100) when format=jpeg")
	shareBlob := fs.Bool("share-blob", false, "Share captured file via dialtone blob share")
	includeB64 := fs.Bool("base64", false, "Emit base64 image framed by AUTOSCREEN_IMG_BEGIN/END markers")
	jsonOut := fs.Bool("json", true, "Emit JSON output")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"full-page": true, "share-blob": true, "base64": true, "json": true})); err != nil {
		return 2
	}
	_ = jsonOut
	dest := strings.TrimSpace(*outPath)
	if fs.NArg() > 0 && dest == "autoscreen-shot.png" {
		dest = strings.TrimSpace(fs.Arg(0))
	}
	actualFormat := strings.ToLower(strings.TrimSpace(*format))
	if actualFormat != "jpeg" {
		actualFormat = "png"
	}
	var imgBytes []byte
	var tabInfo *cdpTab
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		tabInfo = tab
		capture := func(fmtName string) ([]byte, error) {
			params := map[string]any{"format": fmtName}
			if fmtName == "jpeg" {
				q := *quality
				if q < 1 || q > 100 {
					q = 90
				}
				params["quality"] = q
			}
			if *fullPage {
				params["captureBeyondViewport"] = true
			}
			raw, err := conn.Call("Page.captureScreenshot", params, 20*time.Second)
			if err != nil {
				return nil, err
			}
			var res struct {
				Data string `json:"data"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return nil, err
			}
			return base64.StdEncoding.DecodeString(res.Data)
		}
		var err error
		imgBytes, err = capture(actualFormat)
		if err != nil {
			return err
		}
		// Keep remote --base64 transfers well below dialtone exec's 1 MiB stdout cap.
		if *includeB64 && actualFormat == "png" && len(imgBytes) > 650*1024 {
			if jpgBytes, jerr := capture("jpeg"); jerr == nil && len(jpgBytes) < len(imgBytes) {
				imgBytes = jpgBytes
				actualFormat = "jpeg"
			}
		}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if dest != "" && dest != "-" {
		if dir := filepath.Dir(dest); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
		}
		if err := os.WriteFile(dest, imgBytes, 0o644); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	rep := map[string]any{
		"ok":     true,
		"out":    dest,
		"format": actualFormat,
		"bytes":  len(imgBytes),
		"tab_id": tabInfo.ID,
		"url":    tabInfo.URL,
		"title":  tabInfo.Title,
	}
	if *shareBlob {
		ticket, err := shareFileAsDialtoneBlob(dest)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		rep["blob_ticket"] = ticket
	}
	if *includeB64 {
		metaBytes, _ := json.Marshal(rep)
		_, _ = fmt.Fprintf(stdout, "AUTOSCREEN_META:%s\nAUTOSCREEN_PNG_BEGIN\n", string(metaBytes))
		b64 := base64.StdEncoding.EncodeToString(imgBytes)
		for i := 0; i < len(b64); i += 76 {
			end := i + 76
			if end > len(b64) {
				end = len(b64)
			}
			_, _ = fmt.Fprintln(stdout, b64[i:end])
		}
		_, _ = fmt.Fprintln(stdout, "AUTOSCREEN_PNG_END")
		return 0
	}
	return printJSON(stdout, rep)
}

func cmdTabs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tabs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	_ = fs.Bool("json", true, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	tabs, err := cdpListTabs(*port)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, map[string]any{"ok": true, "port": *port, "count": len(tabs), "tabs": tabs})
}

func cmdWindow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("window", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		win, err := cdpSetWindowState(conn, tab.ID, "")
		if err != nil {
			return err
		}
		screenVal, _ := cdpEvalValue(conn, `({screen:{width:screen.width,height:screen.height},inner:{width:innerWidth,height:innerHeight},dpr:devicePixelRatio,url:location.href,title:document.title})`)
		out = map[string]any{"ok": true, "tab_id": tab.ID, "window": win, "viewport": screenVal}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdWindowState(stateName string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(stateName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		win, err := cdpSetWindowState(conn, tab.ID, stateName)
		if err != nil {
			return err
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "state": stateName, "window": win}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdEval(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	exprFlag := fs.String("expr", "", "JavaScript expression to evaluate")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return 2
	}
	expr := strings.TrimSpace(*exprFlag)
	if expr == "" && fs.NArg() > 0 {
		expr = strings.Join(fs.Args(), " ")
	}
	if expr == "" {
		_, _ = fmt.Fprintln(stderr, "eval requires a JavaScript expression")
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		val, err := cdpEvalValue(conn, expr)
		if err != nil {
			return err
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "value": val}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdClick(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("click", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	x := fs.Float64("x", -1, "CSS pixel X")
	y := fs.Float64("y", -1, "CSS pixel Y")
	selector := fs.String("selector", "", "CSS selector to click")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *selector == "" && (*x < 0 || *y < 0) {
		_, _ = fmt.Fprintln(stderr, "click requires --selector CSS or --x X --y Y")
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		cx, cy := *x, *y
		if *selector != "" {
			js := fmt.Sprintf(`(() => { const el = document.querySelector(%q); if (!el) return null; const r = el.getBoundingClientRect(); return { x: r.left + r.width/2, y: r.top + r.height/2 }; })()`, *selector)
			v, err := cdpEvalValue(conn, js)
			if err != nil {
				return err
			}
			m, ok := v.(map[string]any)
			if !ok || m == nil {
				return fmt.Errorf("selector %q not found", *selector)
			}
			cx, _ = m["x"].(float64)
			cy, _ = m["y"].(float64)
		}
		for _, ev := range []map[string]any{
			{"type": "mouseMoved", "x": cx, "y": cy},
			{"type": "mousePressed", "x": cx, "y": cy, "button": "left", "clickCount": 1},
			{"type": "mouseReleased", "x": cx, "y": cy, "button": "left", "clickCount": 1},
		} {
			if _, err := conn.Call("Input.dispatchMouseEvent", ev, 5*time.Second); err != nil {
				return err
			}
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "x": cx, "y": cy, "selector": *selector}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdType(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("type", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	selector := fs.String("selector", "", "Optional CSS selector to focus before typing")
	enter := fs.Bool("enter", false, "Press Enter after inserting text")
	textFlag := fs.String("text", "", "Text to insert")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"enter": true})); err != nil {
		return 2
	}
	text := *textFlag
	if text == "" && fs.NArg() > 0 {
		text = strings.Join(fs.Args(), " ")
	}
	if text == "" {
		_, _ = fmt.Fprintln(stderr, "type requires text")
		return 2
	}
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		if *selector != "" {
			js := fmt.Sprintf(`(() => { const el = document.querySelector(%q); if (!el) return false; el.focus(); return true; })()`, *selector)
			v, err := cdpEvalValue(conn, js)
			if err != nil {
				return err
			}
			if ok, _ := v.(bool); !ok {
				return fmt.Errorf("selector %q not found", *selector)
			}
		}
		if _, err := conn.Call("Input.insertText", map[string]any{"text": text}, 5*time.Second); err != nil {
			return err
		}
		if *enter {
			if err := cdpDispatchKey(conn, "Enter"); err != nil {
				return err
			}
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "typed": len(text), "enter": *enter}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdKey(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	match := fs.String("match", "", "Substring of tab URL or title")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		_, _ = fmt.Fprintln(stderr, "key requires a key name (e.g. Enter, Escape, Tab, F11)")
		return 2
	}
	keyName := fs.Arg(0)
	var out map[string]any
	err := withCDPTab(*port, *match, func(conn *cdpConn, tab *cdpTab) error {
		if err := cdpDispatchKey(conn, keyName); err != nil {
			return err
		}
		out = map[string]any{"ok": true, "tab_id": tab.ID, "key": keyName}
		return nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, out)
}

func cmdDisplays(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("displays", flag.ContinueOnError)
	fs.SetOutput(stderr)
	account := fs.String("account", "", "Chrome profile email (from Local State)")
	profile := fs.String("profile", "", "Explicit Chrome profile directory")
	userDataDir := fs.String("user-data-dir", "", "Debug Chrome user-data-dir")
	port := fs.Int("port", defaultCDPPort, "Chrome DevTools port")
	targetURL := fs.String("url", defaultMonitorURL, "URL to open across displays")
	full := fs.Bool("fullscreen", true, "Open fullscreen on each physical display")
	inspect := fs.Bool("inspect", false, "Inspect monitor bounds and placement")
	resync := fs.Bool("resync-profile", false, "Resync Chrome profile data")
	closeExisting := fs.Bool("close-existing", false, "Close existing debug Chrome first")
	taskName := fs.String("task", "Autoscreen-Chrome-Displays", "Interactive Windows Scheduled Task name")
	dryRun := fs.Bool("dry-run", false, "Preview placement without modifying desktop")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, err := runChromeDisplaysLocal(displaysOptions{
		Account:       *account,
		Profile:       *profile,
		UserDataDir:   *userDataDir,
		DebugPort:     *port,
		URL:           *targetURL,
		Fullscreen:    *full,
		Inspect:       *inspect,
		ResyncProfile: *resync,
		CloseExisting: *closeExisting,
		TaskName:      *taskName,
		DryRun:        *dryRun,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, res)
}

func cmdWindows(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("windows", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pid := fs.Uint("pid", 0, "Filter by process ID")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	wins, err := listDesktopWindows(uint32(*pid))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return printJSON(stdout, map[string]any{"ok": true, "count": len(wins), "windows": wins})
}
