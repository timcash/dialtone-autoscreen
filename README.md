# dialtone-autoscreen

`dialtone-autoscreen` is the Dialtone `autoscreen` plugin for controlling the physical monitor on a remote Windows server (such as `build-1`) directly over the Dialtone `metal` mesh without opening a browser on your laptop.

- **Zero third-party Go dependencies:** stdlib-only Go CLI (`cli.go`, `cdp.go`, `autoscreen.go`, `remote.go`, `monitor_windows.go`) with an embedded RFC 6455 WebSocket Chrome DevTools Protocol client and embedded `scripts/chrome-debug-displays.ps1`.
- **Control `build-1`'s physical monitor from any node:** pass `--node build-1` from macOS or Linux to navigate, reload, fullscreen, click, type, evaluate JS, or capture PNG screenshots (transferred over Dialtone `blob share` / `blob pull`) on `build-1`'s interactive Session 1 console display.
- **One binary, two roles:** runs as `./autoscreen.sh <cmd>` during development and as `dialtone autoscreen <cmd>` once installed as a `blob-binary` Dialtone plugin.

## Install

Linux / macOS (`install.sh`):

```sh
curl -fsSL https://dialtone.earth/releases/dialtone-autoscreen/install.sh | sh
```

Windows PowerShell (`install.ps1`):

```powershell
irm https://dialtone.earth/releases/dialtone-autoscreen/install.ps1 | iex
```

Build and install locally into Dialtone:

```sh
./autoscreen.sh build --all
dialtone channel manifest allow autoscreen --json
./autoscreen.sh deploy --local
dialtone autoscreen test --json
```

## CLI Help (`dialtone autoscreen help`)

```text
usage: dialtone autoscreen <command> [flags]

Monitor control commands (pass --node build-1 from a remote laptop to control build-1's monitor):
  ensure [--node PEER] [--url URL] [--port 9222] [--fullscreen]
                           Ensure Chrome DevTools is running on the physical monitor (Session 1)
  open <url> [--node PEER] [--match SUBSTR] [--fullscreen] [--hard] [--port 9222]
                           Open or navigate the monitor browser to URL (alias: goto)
  reload [--node PEER] [--hard] [--match SUBSTR] [--port 9222]
                           Reload the active monitor tab
  shot [--out FILE.png] [--node PEER] [--match SUBSTR] [--full-page] [--port 9222]
                           Capture a PNG screenshot of the monitor browser (blob transfer for --node)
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
```

## Examples

```sh
# Ensure the robot-chat HUD is fullscreen on build-1's physical monitor
dialtone autoscreen open http://127.0.0.1:5174/ --node build-1 --fullscreen

# Hard-reload build-1's monitor and capture a screenshot back to this machine over Dialtone blob
dialtone autoscreen reload --node build-1 --hard
dialtone autoscreen shot --node build-1 --out /tmp/build1-monitor.png

# Inspect tabs, viewport, or drive the bottom chat input directly on build-1's monitor
dialtone autoscreen tabs --node build-1
dialtone autoscreen window --node build-1
dialtone autoscreen type "status" --selector '[data-testid="chat-term-input"]' --enter --node build-1

# Multi-monitor kiosk wall + Autodesk Fusion minimizer on legion-metal
dialtone autoscreen monitors --node legion-metal --admin
dialtone autoscreen kiosk capture --node legion-metal --admin
dialtone autoscreen kiosk capture --install --relaunch --interval 5s --ensure-every 30s \
  --minimize-apps "Fusion360,Autodesk Fusion,AdskIdentityManager,FusionLauncher,AcCefSubprocess" \
  --node legion-metal --admin
dialtone autoscreen kiosk wall --install --interval 5s --ensure-every 30s --node legion-metal --admin
dialtone autoscreen kiosk minimize --node legion-metal --admin
dialtone autoscreen kiosk status --node legion-metal --admin

# Run Mode A Go repo tests and Mode B installed plugin self-test
./autoscreen.sh test
dialtone autoscreen test --json --runs 3
```
