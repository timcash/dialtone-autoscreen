package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultCDPPort    = 9222
	defaultMonitorURL = "http://127.0.0.1:5174/"
)

// cdpTab mirrors Chrome's /json/list target entry.
type cdpTab struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// cdpVersionInfo mirrors Chrome's /json/version payload.
type cdpVersionInfo struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func cdpBaseURL(port int) string {
	if port <= 0 {
		port = defaultCDPPort
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func cdpGetVersion(port int) (*cdpVersionInfo, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(cdpBaseURL(port) + "/json/version")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json/version status %d", resp.StatusCode)
	}
	var info cdpVersionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, err
	}
	return &info, nil
}

func cdpListTabs(port int) ([]cdpTab, error) {
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(cdpBaseURL(port) + "/json/list")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json/list status %d", resp.StatusCode)
	}
	var all []cdpTab
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, err
	}
	pages := make([]cdpTab, 0, len(all))
	for _, t := range all {
		if t.Type == "page" {
			pages = append(pages, t)
		}
	}
	return pages, nil
}

func cdpPickTab(tabs []cdpTab, match string) (*cdpTab, error) {
	if len(tabs) == 0 {
		return nil, errors.New("no open Chrome page tabs")
	}
	if match == "" {
		t := tabs[0]
		return &t, nil
	}
	needle := strings.ToLower(match)
	for _, t := range tabs {
		if strings.Contains(strings.ToLower(t.URL), needle) || strings.Contains(strings.ToLower(t.Title), needle) {
			found := t
			return &found, nil
		}
	}
	urls := make([]string, 0, len(tabs))
	for _, t := range tabs {
		urls = append(urls, t.URL)
	}
	return nil, fmt.Errorf("no page tab matches %q (open: %s)", match, strings.Join(urls, ", "))
}

// cdpConn is a minimal zero-dependency RFC 6455 WebSocket client for Chrome DevTools Protocol.
type cdpConn struct {
	conn   net.Conn
	br     *bufio.Reader
	nextID int
}

func dialCDP(wsURL string, timeout time.Duration) (*cdpConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqPath, u.Host, wsKey,
	)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("cdp handshake read failed: %w", err)
	}
	if !strings.Contains(statusLine, "101") {
		_ = conn.Close()
		return nil, fmt.Errorf("cdp handshake rejected: %s", strings.TrimSpace(statusLine))
	}
	acceptExpected := wsAcceptKey(wsKey)
	acceptGot := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("cdp handshake header read failed: %w", err)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
			k := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
			v := strings.TrimSpace(trimmed[colon+1:])
			if k == "sec-websocket-accept" {
				acceptGot = v
			}
		}
	}
	if acceptGot != "" && acceptGot != acceptExpected {
		_ = conn.Close()
		return nil, errors.New("cdp handshake Sec-WebSocket-Accept mismatch")
	}
	_ = conn.SetDeadline(time.Time{})
	return &cdpConn{conn: conn, br: br}, nil
}

func wsAcceptKey(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (c *cdpConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *cdpConn) writeFrame(opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var b8 [8]byte
		binary.BigEndian.PutUint64(b8[:], uint64(n))
		hdr = append(hdr, b8[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func (c *cdpConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		var h2 [2]byte
		if _, err := io.ReadFull(c.br, h2[:]); err != nil {
			return nil, err
		}
		fin := (h2[0] & 0x80) != 0
		opcode := h2[0] & 0x0f
		masked := (h2[1] & 0x80) != 0
		plen := uint64(h2[1] & 0x7f)
		switch plen {
		case 126:
			var b2 [2]byte
			if _, err := io.ReadFull(c.br, b2[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(b2[:]))
		case 127:
			var b8 [8]byte
			if _, err := io.ReadFull(c.br, b8[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(b8[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		if plen > 64*1024*1024 {
			return nil, fmt.Errorf("cdp frame too large (%d bytes)", plen)
		}
		payload := make([]byte, plen)
		if plen > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		switch opcode {
		case 0x8: // close
			return nil, io.EOF
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2, 0x0: // text, binary, continuation
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		}
	}
}

func (c *cdpConn) Call(method string, params map[string]any, timeout time.Duration) (json.RawMessage, error) {
	c.nextID++
	reqID := c.nextID
	if params == nil {
		params = map[string]any{}
	}
	rawReq, err := json.Marshal(map[string]any{
		"id":     reqID,
		"method": method,
		"params": params,
	})
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	_ = c.conn.SetDeadline(time.Now().Add(timeout))
	defer c.conn.SetDeadline(time.Time{})

	if err := c.writeFrame(0x1, rawReq); err != nil {
		return nil, err
	}
	for {
		rawResp, err := c.readMessage()
		if err != nil {
			return nil, err
		}
		var env struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rawResp, &env); err != nil {
			continue
		}
		if env.ID != reqID {
			continue // ignore async CDP events
		}
		if env.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

func withCDPTab(port int, match string, fn func(*cdpConn, *cdpTab) error) error {
	tabs, err := cdpListTabs(port)
	if err != nil {
		return err
	}
	tab, err := cdpPickTab(tabs, match)
	if err != nil {
		return err
	}
	if tab.WebSocketDebuggerURL == "" {
		return fmt.Errorf("tab %q has no webSocketDebuggerUrl", tab.URL)
	}
	conn, err := dialCDP(tab.WebSocketDebuggerURL, 6*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(conn, tab)
}

func cdpEvalValue(conn *cdpConn, expr string) (any, error) {
	raw, err := conn.Call("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	}, 20*time.Second)
	if err != nil {
		return nil, err
	}
	var res struct {
		Result struct {
			Type        string `json:"type"`
			Value       any    `json:"value"`
			Description string `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		return nil, fmt.Errorf("js exception: %s", msg)
	}
	if res.Result.Value != nil {
		return res.Result.Value, nil
	}
	if res.Result.Description != "" {
		return res.Result.Description, nil
	}
	return res.Result.Type, nil
}

func cdpDispatchKey(conn *cdpConn, key string) error {
	vk, code, text := mapKeySpec(key)
	downParams := map[string]any{
		"type":                  "rawKeyDown",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": vk,
		"nativeVirtualKeyCode":  vk,
	}
	if text != "" {
		downParams["text"] = text
		downParams["unmodifiedText"] = text
	}
	if _, err := conn.Call("Input.dispatchKeyEvent", downParams, 5*time.Second); err != nil {
		return err
	}
	if text != "" {
		if _, err := conn.Call("Input.dispatchKeyEvent", map[string]any{
			"type": "char",
			"text": text,
			"key":  key,
		}, 5*time.Second); err != nil {
			return err
		}
	}
	_, err := conn.Call("Input.dispatchKeyEvent", map[string]any{
		"type":                  "keyUp",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": vk,
		"nativeVirtualKeyCode":  vk,
	}, 5*time.Second)
	return err
}

func mapKeySpec(key string) (vk int, code string, text string) {
	switch key {
	case "Enter", "Return":
		return 13, "Enter", "\r"
	case "Escape", "Esc":
		return 27, "Escape", ""
	case "Tab":
		return 9, "Tab", "\t"
	case "Backspace":
		return 8, "Backspace", ""
	case "Delete":
		return 46, "Delete", ""
	case "ArrowUp":
		return 38, "ArrowUp", ""
	case "ArrowDown":
		return 40, "ArrowDown", ""
	case "ArrowLeft":
		return 37, "ArrowLeft", ""
	case "ArrowRight":
		return 39, "ArrowRight", ""
	case "Space", " ":
		return 32, "Space", " "
	case "F5":
		return 116, "F5", ""
	case "F11":
		return 122, "F11", ""
	default:
		if len(key) == 1 {
			ch := key[0]
			if ch >= 'a' && ch <= 'z' {
				return int(ch - 32), "Key" + strings.ToUpper(key), key
			}
			if ch >= 'A' && ch <= 'Z' {
				return int(ch), "Key" + key, key
			}
			if ch >= '0' && ch <= '9' {
				return int(ch), "Digit" + key, key
			}
			return int(ch), "", key
		}
		return 0, key, ""
	}
}

func cdpSetWindowState(conn *cdpConn, targetID, windowState string) (map[string]any, error) {
	_, _ = conn.Call("Page.bringToFront", nil, 5*time.Second)
	raw, err := conn.Call("Browser.getWindowForTarget", map[string]any{"targetId": targetID}, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var info struct {
		WindowID int            `json:"windowId"`
		Bounds   map[string]any `json:"bounds"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	if windowState != "" {
		if _, err := conn.Call("Browser.setWindowBounds", map[string]any{
			"windowId": info.WindowID,
			"bounds":   map[string]any{"windowState": windowState},
		}, 5*time.Second); err != nil {
			return nil, err
		}
		// Re-read observed bounds
		if raw2, err2 := conn.Call("Browser.getWindowForTarget", map[string]any{"targetId": targetID}, 5*time.Second); err2 == nil {
			_ = json.Unmarshal(raw2, &info)
		}
	}
	return map[string]any{
		"window_id": info.WindowID,
		"bounds":    info.Bounds,
	}, nil
}
