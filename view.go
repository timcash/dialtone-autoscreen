package main

import (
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

const macFullscreenSwift = `import Cocoa

class FullscreenWindow: NSWindow {
    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { true }
    override func keyDown(with event: NSEvent) {
        if event.keyCode == 53 || event.charactersIgnoringModifiers == "q" || event.charactersIgnoringModifiers == "Q" ||
           (event.modifierFlags.contains(.command) && event.charactersIgnoringModifiers == "w") {
            NSApp.terminate(nil)
        }
    }
    override func mouseDown(with event: NSEvent) {
        NSApp.terminate(nil)
    }
}

guard CommandLine.arguments.count >= 2 else { exit(2) }
let path = CommandLine.arguments[1]
guard let img = NSImage(contentsOfFile: path) else {
    fputs("autoscreen view: failed to load image: \(path)\n", stderr)
    exit(1)
}

let app = NSApplication.shared
app.setActivationPolicy(.regular)

let screen = NSScreen.main ?? NSScreen.screens[0]
let win = FullscreenWindow(
    contentRect: screen.frame,
    styleMask: [.borderless],
    backing: .buffered,
    defer: false,
    screen: screen
)
win.backgroundColor = .black
win.isOpaque = true
win.level = .statusBar
win.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary]

let iv = NSImageView(frame: NSRect(origin: .zero, size: screen.frame.size))
iv.image = img
iv.imageScaling = .scaleProportionallyUpOrDown
iv.imageAlignment = .alignCenter
iv.autoresizingMask = [.width, .height]
win.contentView = iv

let hint = NSTextField(labelWithString: "build-1 monitor · press Esc, Q, or click to close")
hint.font = NSFont.monospacedSystemFont(ofSize: 12, weight: .medium)
hint.textColor = NSColor(white: 0.85, alpha: 0.85)
hint.backgroundColor = NSColor(white: 0.0, alpha: 0.55)
hint.drawsBackground = true
hint.isBezeled = false
hint.isEditable = false
hint.sizeToFit()
hint.frame = NSRect(x: 16, y: 14, width: hint.frame.width + 16, height: hint.frame.height + 6)
iv.addSubview(hint)

win.makeKeyAndOrderFront(nil)
app.activate(ignoringOtherApps: true)
app.run()
`

func cmdView(node string, args []string, stdout, stderr io.Writer) int {
	admin, reason, cleanArgs := extractAdminFlags(args)
	fs := flag.NewFlagSet("view", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "local PNG destination path")
	imagePath := fs.String("image", "", "display an existing local image file without capturing")
	match := fs.String("match", "", "substring to match tab URL or title")
	fullPage := fs.Bool("full-page", false, "capture full page")
	port := fs.Int("port", 9222, "Chrome DevTools port")
	noShow := fs.Bool("no-show", false, "capture only; do not open viewer window")
	reordered := reorderFlags(cleanArgs, map[string]bool{"full-page": true, "no-show": true, "fullscreen": true})
	// Tolerate --fullscreen even though fullscreen is the default for view.
	filtered := make([]string, 0, len(reordered))
	for _, a := range reordered {
		if a == "--fullscreen" || strings.HasPrefix(a, "--fullscreen=") {
			continue
		}
		filtered = append(filtered, a)
	}
	if err := fs.Parse(filtered); err != nil {
		return 2
	}

	localFile := strings.TrimSpace(*imagePath)
	var captureMeta map[string]any
	if localFile == "" {
		localFile = strings.TrimSpace(*outPath)
		if localFile == "" {
			home, _ := os.UserHomeDir()
			tag := node
			if tag == "" {
				tag = "local"
			}
			localFile = filepath.Join(home, ".dialtone", "cache", fmt.Sprintf("autoscreen-view-%s.png", tag))
		}
		shotArgs := []string{"--out", localFile, "--port", strconv.Itoa(*port)}
		if *match != "" {
			shotArgs = append(shotArgs, "--match", *match)
		}
		if *fullPage {
			shotArgs = append(shotArgs, "--full-page")
		}
		var shotBuf strings.Builder
		var rc int
		if node != "" {
			dtBin, err := managedDialtoneBin()
			if err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
			rc = runRemoteShot(dtBin, node, admin, reason, shotArgs, &shotBuf, stderr)
		} else {
			rc = cmdShot(shotArgs, &shotBuf, stderr)
		}
		if rc != 0 {
			return rc
		}
		_ = json.Unmarshal([]byte(shotBuf.String()), &captureMeta)
	}

	absPath, err := filepath.Abs(localFile)
	if err != nil {
		absPath = localFile
	}
	info, err := os.Stat(absPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "autoscreen view: image missing at %s: %v\n", absPath, err)
		return 1
	}

	viewerPID := 0
	if !*noShow {
		pid, err := launchFullscreenViewer(absPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "autoscreen view: launch fullscreen viewer failed: %v\n", err)
			return 1
		}
		viewerPID = pid
	}

	resp := map[string]any{
		"ok":         true,
		"node":       node,
		"image":      absPath,
		"bytes":      info.Size(),
		"fullscreen": !*noShow,
		"viewer_pid": viewerPID,
	}
	if captureMeta != nil {
		if t, ok := captureMeta["ticket_uri"]; ok {
			resp["ticket_uri"] = t
		}
	}
	return printJSON(stdout, resp)
}

func launchFullscreenViewer(imagePath string) (int, error) {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return 0, err
		}
		cacheDir := filepath.Join(home, ".dialtone", "cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return 0, err
		}
		pidFile := filepath.Join(cacheDir, "autoscreen_viewer.pid")
		if raw, err := os.ReadFile(pidFile); err == nil {
			if oldPID, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && oldPID > 1 {
				if proc, err := os.FindProcess(oldPID); err == nil {
					_ = proc.Kill()
				}
			}
		}
		swiftPath := filepath.Join(cacheDir, "autoscreen_fullscreen.swift")
		if err := os.WriteFile(swiftPath, []byte(macFullscreenSwift), 0o644); err != nil {
			return 0, err
		}
		binPath := filepath.Join(cacheDir, "autoscreen_fullscreen_viewer")
		needCompile := true
		if bInfo, err := os.Stat(binPath); err == nil {
			if sInfo, err := os.Stat(swiftPath); err == nil && !bInfo.ModTime().Before(sInfo.ModTime()) {
				needCompile = false
			}
		}
		if needCompile {
			if swiftc, err := exec.LookPath("swiftc"); err == nil {
				if out, err := exec.Command(swiftc, "-O", swiftPath, "-o", binPath).CombinedOutput(); err != nil {
					return 0, fmt.Errorf("swiftc compile failed: %v (%s)", err, strings.TrimSpace(string(out)))
				}
			} else {
				binPath = ""
			}
		}
		var cmd *exec.Cmd
		if binPath != "" {
			cmd = exec.Command(binPath, imagePath)
		} else {
			cmd = exec.Command("/usr/bin/swift", swiftPath, imagePath)
		}
		cmd.Stdout = nil
		cmd.Stderr = nil
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
		// Brief check that the viewer did not immediately fail to launch.
		time.Sleep(150 * time.Millisecond)
		return cmd.Process.Pid, nil
	case "windows":
		cmd := exec.Command("cmd", "/c", "start", "", imagePath)
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		return cmd.Process.Pid, nil
	default:
		cmd := exec.Command("xdg-open", imagePath)
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		return cmd.Process.Pid, nil
	}
}
