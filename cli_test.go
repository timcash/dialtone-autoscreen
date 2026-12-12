package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestHelpAndVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"dialtone " + pluginName, "ensure", "open", "reload", "shot", "tabs", "fullscreen", "eval", "click", "type", "key", "displays", "windows"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help missing %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if code := Run([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit=%d", code)
	}
	if !strings.Contains(out.String(), pluginVersion) {
		t.Fatalf("unexpected version output: %s", out.String())
	}
}

func TestSelfTestAndDoctor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plugins": []map[string]any{
				{"name": pluginName, "verified": true, "blob_digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		})
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	if code := Run([]string{"test", "--self", "--json", "--api", srv.URL, "--runs", "3"}, &out, &errBuf); code != 0 {
		t.Fatalf("self test exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	var rep pluginTestReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if !rep.OK || rep.Schema != "dialtone.plugin.test.v1" || rep.Metrics == nil || rep.Metrics.Runs != 3 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"doctor", "--json", "--api", srv.URL}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
}

func TestExtractNodeFlag(t *testing.T) {
	node, rest := extractNodeFlag([]string{"--node", "build-1", "--fullscreen", "http://127.0.0.1:5174/"})
	if node != "build-1" || len(rest) != 2 || rest[0] != "--fullscreen" {
		t.Fatalf("unexpected split: node=%q rest=%v", node, rest)
	}
	node2, rest2 := extractNodeFlag([]string{"--port=9222", "--node=build-1", "--out", "a.png"})
	if node2 != "build-1" || len(rest2) != 3 {
		t.Fatalf("unexpected split2: node=%q rest=%v", node2, rest2)
	}
}

// startMockCDP launches a real HTTP + RFC 6455 WebSocket mock Chrome DevTools endpoint on loopback.
func startMockCDP(t *testing.T) (port int, methods *[]string, mu *sync.Mutex, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	var callMu sync.Mutex
	var calls []string

	// Tiny valid 1x1 PNG
	tinyPNG := base64.StdEncoding.EncodeToString([]byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		'I', 'H', 'D', 'R', 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Browser": "Chrome/136.0-mock"})
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":                   "tab-1",
				"type":                 "page",
				"title":                "robot-chat HUD",
				"url":                  "http://127.0.0.1:5174/",
				"webSocketDebuggerUrl": fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/tab-1", port),
			},
		})
	})
	mux.HandleFunc("/devtools/page/tab-1", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		accept := wsAcceptKey(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		for {
			reqBytes, err := readServerWSFrame(rw.Reader)
			if err != nil {
				return
			}
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(reqBytes, &req); err != nil {
				return
			}
			callMu.Lock()
			calls = append(calls, req.Method)
			callMu.Unlock()

			var res any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				res = map[string]any{"data": tinyPNG}
			case "Browser.getWindowForTarget":
				res = map[string]any{"windowId": 42, "bounds": map[string]any{"width": 1920, "height": 1080, "windowState": "fullscreen"}}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				if strings.Contains(expr, "getBoundingClientRect") {
					res = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"x": 120.0, "y": 40.0}}}
				} else if strings.Contains(expr, ".focus()") {
					res = map[string]any{"result": map[string]any{"type": "boolean", "value": true}}
				} else {
					res = map[string]any{"result": map[string]any{"type": "string", "value": "robot-chat HUD"}}
				}
			}
			respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
			_ = writeServerWSFrame(conn, respBytes)
		}
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return port, &calls, &callMu, func() { _ = srv.Close() }
}

func readServerWSFrame(br *bufio.Reader) ([]byte, error) {
	var h2 [2]byte
	if _, err := io.ReadFull(br, h2[:]); err != nil {
		return nil, err
	}
	masked := (h2[1] & 0x80) != 0
	plen := uint64(h2[1] & 0x7f)
	if plen == 126 {
		var b2 [2]byte
		if _, err := io.ReadFull(br, b2[:]); err != nil {
			return nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(b2[:]))
	} else if plen == 127 {
		var b8 [8]byte
		if _, err := io.ReadFull(br, b8[:]); err != nil {
			return nil, err
		}
		plen = binary.BigEndian.Uint64(b8[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, plen)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return payload, nil
}

func writeServerWSFrame(w io.Writer, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x81)
	n := len(payload)
	if n < 126 {
		hdr = append(hdr, byte(n))
	} else {
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func TestCDPEndToEndCommands(t *testing.T) {
	port, calls, mu, cleanup := startMockCDP(t)
	defer cleanup()
	p := strconv.Itoa(port)

	tmpDir := t.TempDir()
	shotPath := filepath.Join(tmpDir, "monitor.png")

	cases := [][]string{
		{"tabs", "--port", p},
		{"open", "--port", p, "--ensure=false", "--fullscreen", "http://127.0.0.1:5174/"},
		{"reload", "--port", p, "--hard"},
		{"shot", "--port", p, "--out", shotPath},
		{"window", "--port", p},
		{"fullscreen", "--port", p},
		{"front", "--port", p},
		{"eval", "--port", p, "document.title"},
		{"click", "--port", p, "--selector", "button.send"},
		{"type", "--port", p, "--selector", "input", "--enter", "status"},
		{"key", "--port", p, "Escape"},
	}
	for _, argv := range cases {
		var out, errBuf bytes.Buffer
		if code := Run(argv, &out, &errBuf); code != 0 {
			t.Fatalf("cmd %v failed exit=%d stdout=%s stderr=%s", argv, code, out.String(), errBuf.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("cmd %v invalid json: %v (%s)", argv, err, out.String())
		}
		if ok, _ := doc["ok"].(bool); !ok {
			t.Fatalf("cmd %v returned ok!=true: %s", argv, out.String())
		}
	}

	raw, err := os.ReadFile(shotPath)
	if err != nil || len(raw) < 16 || string(raw[:4]) != "\x89PNG" {
		t.Fatalf("expected PNG screenshot at %s, err=%v len=%d", shotPath, err, len(raw))
	}

	mu.Lock()
	joined := strings.Join(*calls, ",")
	mu.Unlock()
	for _, wantMethod := range []string{"Page.navigate", "Page.reload", "Page.captureScreenshot", "Browser.setWindowBounds", "Input.dispatchMouseEvent", "Input.insertText", "Input.dispatchKeyEvent"} {
		if !strings.Contains(joined, wantMethod) {
			t.Fatalf("expected CDP call %q in %s", wantMethod, joined)
		}
	}
}

func TestIOSAndXcodeParsingAndDryRun(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"ios", "help"}, &out, &errBuf); code != 0 {
		t.Fatalf("ios help exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"devices", "install", "launch", "shot", "tap", "type", "swipe", "logs"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("ios help missing %q", want)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"xcode", "help"}, &out, &errBuf); code != 0 {
		t.Fatalf("xcode help exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"status", "build", "test", "archive", "testflight"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("xcode help missing %q", want)
		}
	}

	sampleDevicectl := []byte(`{
		"result": {
			"devices": [{
				"identifier": "88CD6555-86EF-5AE3-BA4A-6A48BF2BBDFE",
				"connectionProperties": {"pairingState": "paired", "tunnelState": "connected"},
				"deviceProperties": {"name": "tim", "osVersionNumber": "27.2.1", "developerModeStatus": "enabled", "ddiServicesAvailable": true},
				"hardwareProperties": {"marketingName": "iPhone 13", "udid": "00008110-0011223344"}
			}]
		}
	}`)
	phys := parseDevicectlJSON(sampleDevicectl)
	if len(phys) != 1 || phys[0].Name != "tim" || !phys[0].DDIAvailable || phys[0].Model != "iPhone 13" {
		t.Fatalf("unexpected devicectl parse: %+v", phys)
	}

	sampleSimctl := []byte(`{
		"devices": {
			"com.apple.CoreSimulator.SimRuntime.iOS-26-5": [
				{"name": "iPhone 17 Pro", "udid": "SIM-UDID-1", "state": "Booted", "isAvailable": true},
				{"name": "iPad Pro", "udid": "SIM-IPAD", "state": "Shutdown", "isAvailable": true}
			]
		}
	}`)
	sims := parseSimctlJSON(sampleSimctl)
	if len(sims) != 1 || sims[0].UDID != "SIM-UDID-1" || sims[0].State != "Booted" {
		t.Fatalf("unexpected simctl parse: %+v", sims)
	}

	if q := shellQuoteBash("dialtone://pair?a='1'"); q != `'dialtone://pair?a='\''1'\'''` {
		t.Fatalf("unexpected bash quote: %s", q)
	}

	// Verify xcode testflight --dry-run works hermetically off macOS
	tmpProj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpProj, "ios", "Dialtone.xcodeproj"), 0o755); err != nil {
		t.Fatalf("mkdir xcodeproj: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"xcode", "testflight", "--project", tmpProj, "--build-number", "12", "--dry-run"}, &out, &errBuf); code != 0 {
		t.Fatalf("xcode testflight dry-run exit=%d stderr=%s", code, errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc["ok"] != true || doc["dry_run"] != true {
		t.Fatalf("unexpected dry-run output: %s", out.String())
	}
}
