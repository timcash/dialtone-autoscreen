package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
)

func runDoctor(args []string, stdout, stderr io.Writer) int {
	wantJSON := false
	apiURL := os.Getenv("DIALTONE_API")
	if apiURL == "" {
		apiURL = "http://127.0.0.1:8788"
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			wantJSON = true
		case "--api":
			if i+1 >= len(args) {
				return 2
			}
			i++
			apiURL = args[i]
		default:
			return 2
		}
	}
	verified, digest, _, daemonErr := checkDaemonPluginVerified(apiURL, pluginName)
	leaked := leakedSecretEnvVars(os.Environ())
	rep := map[string]any{
		"plugin":             pluginName,
		"version":            pluginVersion,
		"runtime":            pluginRuntime,
		"os":                 runtime.GOOS,
		"arch":               runtime.GOARCH,
		"plugin_verified":    verified,
		"plugin_digest":      digest,
		"leaked_secret_vars": leaked,
		"ok":                 verified && len(leaked) == 0,
	}
	if daemonErr != nil {
		rep["daemon_error"] = daemonErr.Error()
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		_, _ = fmt.Fprintf(stdout, "plugin: %s %s (%s/%s) verified=%v\n",
			pluginName, pluginVersion, runtime.GOOS, runtime.GOARCH, verified)
	}
	if len(leaked) > 0 {
		return 1
	}
	if !verified {
		return 3
	}
	return 0
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	wantJSON := false
	for _, a := range args {
		if a == "--json" {
			wantJSON = true
		} else {
			return 2
		}
	}
	node := os.Getenv("DIALTONE_NODE")
	if node == "" {
		node, _ = os.Hostname()
	}
	info := map[string]any{
		"plugin":  pluginName,
		"version": pluginVersion,
		"runtime": pluginRuntime,
		"node":    node,
		"os":      runtime.GOOS,
		"arch":    runtime.GOARCH,
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(info)
	} else {
		_, _ = fmt.Fprintf(stdout, "plugin: %s %s (%s)\n", pluginName, pluginVersion, pluginRuntime)
	}
	return 0
}
