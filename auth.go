package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type authStatusReport struct {
	Provider   string `json:"provider"`
	Target     string `json:"target"`
	Kind       string `json:"kind"`
	Configured bool   `json:"configured"`
	Verified   bool   `json:"verified"`
	Status     string `json:"status"`
	NextStep   string `json:"next_step"`
}

func runAuth(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		_, _ = fmt.Fprintf(stdout, "usage: dialtone %s auth <status|help> [--json]\n", pluginName)
		return 0
	}
	if args[0] != "status" {
		_, _ = fmt.Fprintf(stderr, "unknown auth subcommand %q\n", args[0])
		return 2
	}
	wantJSON := false
	for _, a := range args[1:] {
		if a == "--json" {
			wantJSON = true
		} else {
			_, _ = fmt.Fprintf(stderr, "unknown auth flag %q\n", a)
			return 2
		}
	}
	rep := authStatusReport{Status: "not_configured", NextStep: "no provider auth configured"}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		_, _ = fmt.Fprintf(stdout, "status: %s\n", rep.Status)
	}
	if rep.Verified {
		return 0
	}
	return 1
}

func isHelpArg(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "help", "-h", "--help":
		return true
	default:
		return false
	}
}
