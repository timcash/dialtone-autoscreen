//go:build !windows

package main

import (
	"fmt"
	"runtime"
)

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

func listDesktopWindows(_ uint32) ([]windowEntry, error) {
	return nil, fmt.Errorf("local desktop windows enumeration is Windows-only (host is %s); pass --node build-1 to control the build-1 server monitor", runtime.GOOS)
}

func ensureMonitorBrowser(_ int, _, _, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("local physical monitor launch is Windows-only (host is %s); pass --node build-1 to control the build-1 server monitor without opening a browser on this laptop", runtime.GOOS)
}

func runChromeDisplaysLocal(_ displaysOptions) (map[string]any, error) {
	return nil, fmt.Errorf("local chrome displays placement is Windows-only (host is %s); pass --node build-1 to control the build-1 server monitor", runtime.GOOS)
}
