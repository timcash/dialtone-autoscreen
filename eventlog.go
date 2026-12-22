package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type pluginEventLogRecord struct {
	TS        string `json:"ts"`
	Channel   string `json:"channel"`
	Level     string `json:"level"`
	Kind      string `json:"kind"`
	Host      string `json:"host"`
	Plugin    string `json:"plugin"`
	Source    string `json:"source"`
	Component string `json:"component"`
	User      string `json:"user"`
	Code      string `json:"code,omitempty"`
	File      string `json:"file,omitempty"`
	Func      string `json:"func,omitempty"`
	Line      int    `json:"line,omitempty"`
	Message   string `json:"message"`
	Detail    string `json:"detail,omitempty"`
}

func pluginHostName() string {
	if h := strings.TrimSpace(os.Getenv("DIALTONE_NODE_NAME")); h != "" {
		return h
	}
	h, err := os.Hostname()
	if err != nil || strings.TrimSpace(h) == "" {
		return "unknown"
	}
	return strings.TrimSpace(h)
}

func pluginChannelName() string {
	if ch := strings.TrimSpace(os.Getenv("DIALTONE_CHANNEL")); ch != "" {
		return ch
	}
	return "metal"
}

func pluginUserName() string {
	if u := strings.TrimSpace(os.Getenv("DIALTONE_USER")); u != "" {
		return u
	}
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	return "system"
}

// emitPluginEvent writes a basic structured install/error/event log locally (JSONL ring)
// and best-effort forwards it to the local dialtone daemon and dialtone.earth without blocking.
func emitPluginEvent(level, kind, code, message, detail string) {
	if os.Getenv("DIALTONE_DISABLE_EVENT_LOGS") == "1" {
		return
	}
	msg := SanitizeMessage(message)
	if msg == "-" {
		return
	}
	file, fnName, line := CallerLocation(2)
	rec := pluginEventLogRecord{
		TS:        time.Now().Format(TimestampLayout),
		Channel:   pluginChannelName(),
		Level:     ParseLevel(level).String(),
		Kind:      kind,
		Host:      pluginHostName(),
		Plugin:    pluginName,
		Source:    pluginHostName(),
		Component: pluginName,
		User:      pluginUserName(),
		Code:      code,
		File:      file,
		Func:      fnName,
		Line:      line,
		Message:   msg,
		Detail:    SanitizeMessage(detail),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}

	home, _ := os.UserHomeDir()
	if home != "" {
		logDir := filepath.Join(home, ".dialtone", "logs")
		if os.MkdirAll(logDir, 0o700) == nil {
			logPath := filepath.Join(logDir, pluginName+".jsonl")
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = f.Write(append(raw, '\n'))
				_ = f.Close()
			}
		}
	}

	// Skip network posts during hermetic `go test` runs unless explicitly enabled.
	if strings.HasSuffix(os.Args[0], ".test") && os.Getenv("DIALTONE_TEST_NET_LOGS") != "1" {
		return
	}

	client := &http.Client{Timeout: 1500 * time.Millisecond}

	// 1. Forward to local dialtone daemon /api/channel/log if token exists.
	if home != "" {
		if tokBytes, err := os.ReadFile(filepath.Join(home, ".dialtone", "api-token")); err == nil {
			tok := strings.TrimSpace(string(tokBytes))
			if tok != "" {
				body, _ := json.Marshal(map[string]any{
					"level":   rec.Level,
					"source":  rec.Plugin,
					"kind":    rec.Kind,
					"message": fmt.Sprintf("[%s] %s", rec.Code, rec.Message),
				})
				req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8788/api/channel/log", bytes.NewReader(body))
				if err == nil {
					req.Header.Set("Authorization", "Bearer "+tok)
					req.Header.Set("Content-Type", "application/json")
					if resp, err := client.Do(req); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
			}
		}
	}

	// 2. Forward to dialtone.earth /api/channels/<ch>/logs if authenticated CLI token exists.
	if home != "" {
		if tokBytes, err := os.ReadFile(filepath.Join(home, ".config-dialtone-earth", "token")); err == nil {
			tok := strings.TrimSpace(string(tokBytes))
			if tok != "" {
				hub := strings.TrimRight(strings.TrimSpace(os.Getenv("DIALTONE_HUB_URL")), "/")
				if hub == "" {
					hub = "https://dialtone.earth"
				}
				ep := fmt.Sprintf("%s/api/channels/%s/logs", hub, url.PathEscape(rec.Channel))
				req, err := http.NewRequest(http.MethodPost, ep, bytes.NewReader(raw))
				if err == nil {
					req.Header.Set("Authorization", "Bearer "+tok)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("User-Agent", "dialtone-plugin-"+pluginName+"/"+pluginVersion)
					if resp, err := client.Do(req); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
			}
		}
	}
}

// runLogsCmd lazily queries structured logs for this plugin (or any host/plugin/user) from dialtone.earth.
func runLogsCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	channel := fs.String("channel", pluginChannelName(), "channel slug")
	host := fs.String("host", "", "filter by host")
	plugin := fs.String("plugin", pluginName, "filter by plugin (use 'all' for every plugin)")
	user := fs.String("user", "", "filter by user")
	level := fs.String("level", "", "filter by level (error|warn|info|debug)")
	kind := fs.String("kind", "", "filter by kind (install|error|event|auth|plugin|video)")
	sortBy := fs.String("sort", "ts_desc", "sort order (ts_desc|ts_asc|level_desc|host_asc|plugin_asc|user_asc)")
	query := fs.String("q", "", "substring search")
	limit := fs.Int("limit", 30, "page size")
	cursor := fs.String("cursor", "", "pagination cursor")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	home, _ := os.UserHomeDir()
	tokBytes, err := os.ReadFile(filepath.Join(home, ".config-dialtone-earth", "token"))
	if err != nil || strings.TrimSpace(string(tokBytes)) == "" {
		// Offline fallback: read local JSONL plugin log.
		raw, rerr := os.ReadFile(filepath.Join(home, ".dialtone", "logs", pluginName+".jsonl"))
		if rerr != nil {
			_, _ = fmt.Fprintf(stderr, "dialtone %s logs: not signed into dialtone.earth and no local log file found\n", pluginName)
			return 1
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) > *limit {
			lines = lines[len(lines)-*limit:]
		}
		for _, ln := range lines {
			_, _ = fmt.Fprintln(stdout, ln)
		}
		return 0
	}

	hub := strings.TrimRight(strings.TrimSpace(os.Getenv("DIALTONE_HUB_URL")), "/")
	if hub == "" {
		hub = "https://dialtone.earth"
	}
	q := url.Values{}
	q.Set("limit", fmt.Sprintf("%d", *limit))
	q.Set("sort", *sortBy)
	if strings.TrimSpace(*cursor) != "" {
		q.Set("cursor", strings.TrimSpace(*cursor))
	}
	if strings.TrimSpace(*host) != "" {
		q.Set("host", strings.TrimSpace(*host))
	}
	if strings.TrimSpace(*plugin) != "" && strings.ToLower(strings.TrimSpace(*plugin)) != "all" {
		q.Set("plugin", strings.TrimSpace(*plugin))
	}
	if strings.TrimSpace(*user) != "" {
		q.Set("user", strings.TrimSpace(*user))
	}
	if strings.TrimSpace(*level) != "" {
		q.Set("level", strings.TrimSpace(*level))
	}
	if strings.TrimSpace(*kind) != "" {
		q.Set("kind", strings.TrimSpace(*kind))
	}
	if strings.TrimSpace(*query) != "" {
		q.Set("q", strings.TrimSpace(*query))
	}

	ep := fmt.Sprintf("%s/api/channels/%s/logs?%s", hub, url.PathEscape(*channel), q.Encode())
	req, err := http.NewRequest(http.MethodGet, ep, nil)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone %s logs: %v\n", pluginName, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tokBytes)))
	req.Header.Set("User-Agent", "dialtone-plugin-"+pluginName+"/"+pluginVersion)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone %s logs: %v\n", pluginName, err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		_, _ = fmt.Fprintf(stderr, "dialtone %s logs: HTTP %d: %s\n", pluginName, resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	if *asJSON {
		_, _ = stdout.Write(body)
		return 0
	}
	var parsed struct {
		Total      int                    `json:"total"`
		Matched    int                    `json:"matched"`
		HasMore    bool                   `json:"has_more"`
		NextCursor string                 `json:"next_cursor"`
		Entries    []pluginEventLogRecord `json:"entries"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		_, _ = stdout.Write(body)
		return 0
	}
	for _, e := range parsed.Entries {
		_, _ = fmt.Fprintf(stdout, "%s  %-5s %-7s %-16s %-14s %-18s %s\n",
			e.TS, strings.ToUpper(e.Level), strings.ToUpper(e.Kind), e.Host, e.Plugin, e.User, e.Message)
	}
	if parsed.HasMore {
		_, _ = fmt.Fprintf(stderr, "# showing %d of %d matched (%d total) — next page: --cursor %s\n",
			len(parsed.Entries), parsed.Matched, parsed.Total, parsed.NextCursor)
	}
	return 0
}
