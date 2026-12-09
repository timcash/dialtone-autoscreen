package main

import (
	"bytes"
	"encoding/base64"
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
)

var blobTicketRe = regexp.MustCompile(`iroh-blobs://ticket/[^\s"']+|blob[a-z0-9]{20,}`)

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

// shellQuoteRemote quotes a single argument for remote execution via dialtone exec.
func shellQuoteRemote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// runOnRemoteNode executes `dialtone autoscreen <subcmd> <args...>` on the target
// peer node over the Dialtone metal channel using `dialtone exec --node <peer>`.
func runOnRemoteNode(node, subcmd string, subArgs []string, stdout, stderr io.Writer) int {
	dtBin, err := managedDialtoneBin()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	// Special path for `shot`: capture to a temp file on the remote peer, share as
	// a Dialtone blob, and pull cleanly to the local --out file over metal QUIC.
	if subcmd == "shot" {
		return runRemoteShot(dtBin, node, subArgs, stdout, stderr)
	}

	// Invoke the installed `dialtone autoscreen` plugin binary on the peer.
	// Using powershell/auto command string compatible with Windows (build-1) and Unix peers.
	remoteParts := make([]string, 0, len(subArgs)+3)
	remoteParts = append(remoteParts, "& $dt", "autoscreen", subcmd)
	for _, a := range subArgs {
		remoteParts = append(remoteParts, shellQuoteRemote(a))
	}
	psLine := `$dt = Join-Path $HOME '.dialtone\bin\dialtone.exe'; if (-not (Test-Path $dt)) { $dt = 'dialtone' }; ` + strings.Join(remoteParts, " ")

	cmd := exec.Command(dtBin, "exec", "--node", node, "--shell", "powershell", "--", psLine)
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

func runRemoteShot(dtBin, node string, subArgs []string, stdout, stderr io.Writer) int {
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
		localOut = "autoscreen-shot.png"
	}

	remoteParts := make([]string, 0, len(forward)+6)
	remoteParts = append(remoteParts, "& $dt", "autoscreen", "shot", "--out", "'-'", "--base64", "--json")
	for _, a := range forward {
		remoteParts = append(remoteParts, shellQuoteRemote(a))
	}
	psLine := `$dt = Join-Path $HOME '.dialtone\bin\dialtone.exe'; if (-not (Test-Path $dt)) { $dt = 'dialtone' }; ` +
		strings.Join(remoteParts, " ")

	var rawOut, rawErr bytes.Buffer
	cmd := exec.Command(dtBin, "exec", "--node", node, "--shell", "powershell", "--", psLine)
	cmd.Stdout = &rawOut
	cmd.Stderr = &rawErr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "remote shot on %s failed: %v\n%s%s", node, err, rawOut.String(), rawErr.String())
		return 1
	}

	body := rawOut.String()
	const beginMarker = "AUTOSCREEN_PNG_BEGIN"
	const endMarker = "AUTOSCREEN_PNG_END"
	iStart := strings.Index(body, beginMarker)
	iEnd := strings.Index(body, endMarker)
	if iStart < 0 || iEnd <= iStart {
		_, _ = fmt.Fprintf(stderr, "remote shot on %s did not return PNG payload\n", node)
		return 1
	}
	rawB64 := body[iStart+len(beginMarker) : iEnd]
	cleanB64 := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, rawB64)
	pngBytes, err := base64.StdEncoding.DecodeString(cleanB64)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "decode remote screenshot PNG failed: %v\n", err)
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
	resp := map[string]any{}
	if mIdx := strings.Index(body, "AUTOSCREEN_META:"); mIdx >= 0 {
		metaRest := body[mIdx+len("AUTOSCREEN_META:") : iStart]
		_ = json.Unmarshal([]byte(strings.TrimSpace(metaRest)), &resp)
	}
	resp["ok"] = true
	resp["node"] = node
	resp["out"] = localOut
	resp["bytes"] = len(outBytes)
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
	return 0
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
