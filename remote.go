package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var blobTicketRe = regexp.MustCompile("iroh-blobs://" + `ticket/[^\s"']+|blob[a-z0-9]{20,}`)

func managedDialtoneBin() (string, error) {
	if env := strings.TrimSpace(os.Getenv("DIALTONE_BIN")); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env, nil
		}
	}
	home, _ := os.UserHomeDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	candidate := filepath.Join(home, ".dialtone", "bin", "dialtone"+ext)
	if _, err := os.Stat(candidate); err == nil {
		return candidate, nil
	}
	if p, err := exec.LookPath("dialtone"); err == nil {
		return p, nil
	}
	return "", errors.New("dialtone binary not found in ~/.dialtone/bin or PATH")
}

// extractNodeFlag scans args for --node <peer> or --node=<peer> and returns
// (peer, remainingArgsWithoutNode).
func extractNodeFlag(args []string) (string, []string) {
	var node string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--node" && i+1 < len(args) {
			node = strings.TrimSpace(args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "--node=") {
			node = strings.TrimSpace(strings.TrimPrefix(a, "--node="))
			continue
		}
		rest = append(rest, a)
	}
	return node, rest
}

// extractAdminFlags extracts --admin and --reason <text> for dialtone exec forwarding.
func extractAdminFlags(args []string) (bool, string, []string) {
	admin := false
	reason := ""
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--admin" {
			admin = true
			continue
		}
		if a == "--reason" && i+1 < len(args) {
			reason = strings.TrimSpace(args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "--reason=") {
			reason = strings.TrimSpace(strings.TrimPrefix(a, "--reason="))
			continue
		}
		rest = append(rest, a)
	}
	return admin, reason, rest
}

func buildDialtoneExecArgs(node, shell string, admin bool, reason string, timeout string, line string) []string {
	out := []string{"exec", "--node", node, "--shell", shell}
	if admin {
		out = append(out, "--admin")
		if reason != "" {
			out = append(out, "--reason", reason)
		}
	}
	if timeout != "" {
		out = append(out, "--timeout", timeout)
	}
	out = append(out, "--", line)
	return out
}

// shellQuoteRemote quotes a single argument for remote execution via dialtone exec.
func shellQuoteRemote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// shellQuoteBash quotes a single argument safely for POSIX bash.
func shellQuoteBash(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runOnRemoteNode executes `dialtone autoscreen <subcmd> <args...>` on the target
// peer node over the Dialtone metal channel using `dialtone exec --node <peer>`.
func runOnRemoteNode(node, subcmd string, subArgs []string, stdout, stderr io.Writer) int {
	dtBin, err := managedDialtoneBin()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	admin, reason, cleanArgs := extractAdminFlags(subArgs)

	// macOS/Unix targets: iOS, Xcode, and macOS desktop commands always run via bash on macOS peers (e.g. rosie).
	if subcmd == "ios" || subcmd == "xcode" || subcmd == "macos" || subcmd == "mac" {
		if (subcmd == "ios" || subcmd == "macos" || subcmd == "mac") && len(cleanArgs) > 0 && (cleanArgs[0] == "shot" || cleanArgs[0] == "screenshot") {
			return runRemoteUnixSubShot(dtBin, node, admin, reason, subcmd, cleanArgs[1:], stdout, stderr)
		}
		return runOnRemoteUnixNode(dtBin, node, admin, reason, subcmd, cleanArgs, stdout, stderr)
	}

	// Special path for `shot`: capture to a temp file on the remote peer, share as
	// a Dialtone blob, and pull cleanly to the local --out file over metal QUIC.
	if subcmd == "shot" {
		return runRemoteShot(dtBin, node, admin, reason, cleanArgs, stdout, stderr)
	}
	if subcmd == "kiosk" && len(cleanArgs) > 0 && (cleanArgs[0] == "shot" || cleanArgs[0] == "screenshot") {
		return runRemoteKioskShot(dtBin, node, admin, reason, cleanArgs[1:], stdout, stderr)
	}

	// Invoke the installed `dialtone autoscreen` plugin binary on the peer.
	// Using powershell/auto command string compatible with Windows (build-1, legion-metal) and Unix peers.
	remoteParts := make([]string, 0, len(cleanArgs)+3)
	remoteParts = append(remoteParts, "& $dt", "autoscreen", subcmd)
	for _, a := range cleanArgs {
		remoteParts = append(remoteParts, shellQuoteRemote(a))
	}
	psLine := `$dt = Join-Path $HOME '.dialtone\bin\dialtone.exe'; if (-not (Test-Path $dt)) { $dt = 'dialtone' }; ` + strings.Join(remoteParts, " ")

	cmd := exec.Command(dtBin, buildDialtoneExecArgs(node, "powershell", admin, reason, "", psLine)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen remote exec on %s failed: %v\n", node, err)
		return 1
	}
	return 0
}

func runOnRemoteUnixNode(dtBin, node string, admin bool, reason, subcmd string, subArgs []string, stdout, stderr io.Writer) int {
	parts := make([]string, 0, len(subArgs)+3)
	parts = append(parts, `dialtone`, "autoscreen", shellQuoteBash(subcmd))
	for _, a := range subArgs {
		parts = append(parts, shellQuoteBash(a))
	}
	bashLine := `export PATH="$HOME/.dialtone/bin:$PATH"; ` + strings.Join(parts, " ")
	cmd := exec.Command(dtBin, buildDialtoneExecArgs(node, "bash", admin, reason, "240s", bashLine)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(stderr, "dialtone autoscreen remote exec on %s failed: %v\n", node, err)
		return 1
	}
	return 0
}

func runRemoteUnixSubShot(dtBin, node string, admin bool, reason, subcmd string, subArgs []string, stdout, stderr io.Writer) int {
	localOut := ""
	forward := make([]string, 0, len(subArgs))
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--out" && i+1 < len(subArgs) {
			localOut = subArgs[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--out=") {
			localOut = strings.TrimPrefix(a, "--out=")
			continue
		}
		forward = append(forward, a)
	}
	if localOut == "" {
		localOut = subcmd + "-shot.png"
	}

	remoteTmp := fmt.Sprintf("/tmp/autoscreen-%s-shot-%d.png", subcmd, time.Now().UnixNano())
	parts := []string{"dialtone", "autoscreen", shellQuoteBash(subcmd), "shot", "--out", shellQuoteBash(remoteTmp)}
	for _, a := range forward {
		parts = append(parts, shellQuoteBash(a))
	}
	bashLine := fmt.Sprintf(
		`set -euo pipefail; export PATH="$HOME/.dialtone/bin:$PATH"; trap 'rm -f %s' EXIT; %s >/dev/null; dialtone blob share %s`,
		shellQuoteBash(remoteTmp),
		strings.Join(parts, " "),
		shellQuoteBash(remoteTmp),
	)

	var rawOut, rawErr bytes.Buffer
	cmd := exec.Command(dtBin, buildDialtoneExecArgs(node, "bash", admin, reason, "90s", bashLine)...)
	cmd.Stdout = &rawOut
	cmd.Stderr = &rawErr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "remote %s shot on %s failed: %v\n%s%s", subcmd, node, err, rawOut.String(), rawErr.String())
		return 1
	}

	return pullRemoteShotBlob(dtBin, node, localOut, rawOut.String(), stdout, stderr)
}

func pullRemoteShotBlob(dtBin, node, localOut, body string, stdout, stderr io.Writer) int {
	var shareDoc map[string]any
	if idx := strings.LastIndexByte(body, '{'); idx >= 0 {
		_ = json.Unmarshal([]byte(body[idx:]), &shareDoc)
	}
	ticket, _ := shareDoc["ticket_uri"].(string)
	if ticket == "" {
		ticket = blobTicketRe.FindString(body)
	}
	if ticket == "" {
		_, _ = fmt.Fprintf(stderr, "remote shot on %s did not return blob ticket:\n%s\n", node, strings.TrimSpace(body))
		return 1
	}

	pullOut, err := exec.Command(dtBin, "blob", "pull", ticket).CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone blob pull failed: %v (%s)\n", err, strings.TrimSpace(string(pullOut)))
		return 1
	}
	var pullDoc map[string]any
	if idx := strings.IndexByte(string(pullOut), '{'); idx >= 0 {
		_ = json.Unmarshal(pullOut[idx:], &pullDoc)
	}
	blake3Hash, _ := pullDoc["blake3_hash"].(string)
	if blake3Hash == "" {
		blake3Hash, _ = shareDoc["blake3_hash"].(string)
	}
	if blake3Hash == "" {
		_, _ = fmt.Fprintf(stderr, "dialtone blob pull did not report blake3_hash: %s\n", strings.TrimSpace(string(pullOut)))
		return 1
	}

	home, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	blobDataPath := filepath.Join(home, ".dialtone", "blobs", "data", blake3Hash+".data")
	pngBytes, err := os.ReadFile(blobDataPath)
	if err != nil || len(pngBytes) == 0 {
		_, _ = fmt.Fprintf(stderr, "failed to read pulled blob data at %s: %v\n", blobDataPath, err)
		return 1
	}

	outBytes := pngBytes
	isJPEG := len(pngBytes) >= 2 && pngBytes[0] == 0xff && pngBytes[1] == 0xd8
	if isJPEG && strings.HasSuffix(strings.ToLower(localOut), ".png") {
		if img, jerr := jpeg.Decode(bytes.NewReader(pngBytes)); jerr == nil {
			var pbuf bytes.Buffer
			if perr := png.Encode(&pbuf, img); perr == nil {
				outBytes = pbuf.Bytes()
			}
		}
	}
	if dir := filepath.Dir(localOut); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if err := os.WriteFile(localOut, outBytes, 0o644); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	resp := map[string]any{
		"ok":          true,
		"node":        node,
		"out":         localOut,
		"bytes":       len(outBytes),
		"ticket_uri":  ticket,
		"blake3_hash": blake3Hash,
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
	return 0
}

func runRemoteShot(dtBin, node string, admin bool, reason string, subArgs []string, stdout, stderr io.Writer) int {
	return runRemoteWindowsBlobShot(dtBin, node, admin, reason, []string{"shot"}, "autoscreen-shot.png", subArgs, stdout, stderr)
}

func runRemoteKioskShot(dtBin, node string, admin bool, reason string, subArgs []string, stdout, stderr io.Writer) int {
	return runRemoteWindowsBlobShot(dtBin, node, admin, reason, []string{"kiosk", "shot"}, "autoscreen-kiosk-shot.png", subArgs, stdout, stderr)
}

func runRemoteWindowsBlobShot(dtBin, node string, admin bool, reason string, remoteCmd []string, defaultOut string, subArgs []string, stdout, stderr io.Writer) int {
	localOut := ""
	forward := make([]string, 0, len(subArgs)+2)
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--out" && i+1 < len(subArgs) {
			localOut = subArgs[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--out=") {
			localOut = strings.TrimPrefix(a, "--out=")
			continue
		}
		if a == "--share-blob" || a == "--base64" {
			continue
		}
		forward = append(forward, a)
	}
	if localOut == "" {
		localOut = defaultOut
	}

	remoteTmpName := fmt.Sprintf("autoscreen-shot-%d.png", time.Now().UnixNano())
	remoteParts := make([]string, 0, len(remoteCmd)+len(forward)+4)
	remoteParts = append(remoteParts, "& $dt", "autoscreen")
	remoteParts = append(remoteParts, remoteCmd...)
	remoteParts = append(remoteParts, "--out", "$tmp")
	for _, a := range forward {
		remoteParts = append(remoteParts, shellQuoteRemote(a))
	}
	psLine := fmt.Sprintf(
		`$ErrorActionPreference = 'Stop'; `+
			`$dt = Join-Path $HOME '.dialtone\bin\dialtone.exe'; if (-not (Test-Path $dt)) { $dt = 'dialtone' }; `+
			`$tmp = Join-Path ([IO.Path]::GetTempPath()) %s; `+
			`try { %s | Out-Null; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; & $dt blob share $tmp } `+
			`finally { Remove-Item -Force -ErrorAction SilentlyContinue $tmp }`,
		shellQuoteRemote(remoteTmpName),
		strings.Join(remoteParts, " "),
	)

	var rawOut, rawErr bytes.Buffer
	cmd := exec.Command(dtBin, buildDialtoneExecArgs(node, "powershell", admin, reason, "90s", psLine)...)
	cmd.Stdout = &rawOut
	cmd.Stderr = &rawErr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "remote %s on %s failed: %v\n%s%s", strings.Join(remoteCmd, " "), node, err, rawOut.String(), rawErr.String())
		return 1
	}

	return pullRemoteShotBlob(dtBin, node, localOut, rawOut.String(), stdout, stderr)
}

func shareFileAsDialtoneBlob(path string) (string, error) {
	dtBin, err := managedDialtoneBin()
	if err != nil {
		return "", err
	}
	out, err := exec.Command(dtBin, "blob", "share", path).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("dialtone blob share failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	var doc map[string]any
	if idx := strings.IndexByte(string(out), '{'); idx >= 0 {
		if json.Unmarshal(out[idx:], &doc) == nil {
			if uri, ok := doc["ticket_uri"].(string); ok && uri != "" {
				return uri, nil
			}
		}
	}
	ticket := blobTicketRe.FindString(string(out))
	if ticket == "" {
		return "", fmt.Errorf("no blob ticket found in dialtone blob share output: %s", strings.TrimSpace(string(out)))
	}
	return ticket, nil
}
