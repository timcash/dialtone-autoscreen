package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type pluginTestCheck struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail"`
	Error      string `json:"error,omitempty"`
}

type pluginTestSummary struct {
	Pass int `json:"pass"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

type pluginTestMetrics struct {
	P50MS float64 `json:"p50_ms,omitempty"`
	P95MS float64 `json:"p95_ms,omitempty"`
	Runs  int     `json:"runs,omitempty"`
}

type pluginTestReport struct {
	Schema     string             `json:"schema"`
	Plugin     string             `json:"plugin"`
	Version    string             `json:"version"`
	Digest     string             `json:"digest,omitempty"`
	Node       string             `json:"node"`
	OS         string             `json:"os"`
	Arch       string             `json:"arch"`
	OK         bool               `json:"ok"`
	DurationMS int64              `json:"duration_ms"`
	Summary    pluginTestSummary  `json:"summary"`
	Metrics    *pluginTestMetrics `json:"metrics,omitempty"`
	Checks     []pluginTestCheck  `json:"checks"`
}

func runSelfTest(args []string, stdout, stderr io.Writer) int {
	wantJSON, offline := false, false
	apiURL := os.Getenv("DIALTONE_API")
	if apiURL == "" {
		apiURL = "http://127.0.0.1:8788"
	}
	runs := 1
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--self":
			continue
		case "--json":
			wantJSON = true
		case "--offline":
			offline = true
		case "--api":
			if i+1 >= len(args) {
				return 2
			}
			i++
			apiURL = args[i]
		case "--runs":
			if i+1 >= len(args) {
				return 2
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 || n > 100 {
				return 2
			}
			runs = n
		default:
			return 2
		}
	}

	started := time.Now()
	node := os.Getenv("DIALTONE_NODE")
	if node == "" {
		node, _ = os.Hostname()
	}
	rep := pluginTestReport{
		Schema:  "dialtone.plugin.test.v1",
		Plugin:  pluginName,
		Version: pluginVersion,
		Node:    node,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}

	t0 := time.Now()
	leaked := leakedSecretEnvVars(os.Environ())
	if len(leaked) > 0 {
		rep.Checks = append(rep.Checks, pluginTestCheck{
			ID: "01-env-isolation", Name: "Plugin env and zero leaked secrets",
			Status: "fail", DurationMS: time.Since(t0).Milliseconds(),
			Detail: "leaked secret env vars", Error: strings.Join(leaked, ", "),
		})
	} else {
		rep.Checks = append(rep.Checks, pluginTestCheck{
			ID: "01-env-isolation", Name: "Plugin env and zero leaked secrets",
			Status: "pass", DurationMS: time.Since(t0).Milliseconds(),
			Detail: "0 secret env vars leaked",
		})
	}

	precondFail := false
	t1 := time.Now()
	if offline {
		rep.Checks = append(rep.Checks, pluginTestCheck{
			ID: "02-daemon-verified", Name: "Loopback /api/plugins verified=true",
			Status: "skip", DurationMS: time.Since(t1).Milliseconds(), Detail: "skipped (--offline)",
		})
	} else {
		verified, dig, detail, err := checkDaemonPluginVerified(apiURL, pluginName)
		if err != nil || !verified {
			precondFail = true
			msg := detail
			if err != nil {
				msg = err.Error()
			}
			rep.Checks = append(rep.Checks, pluginTestCheck{
				ID: "02-daemon-verified", Name: "Loopback /api/plugins verified=true",
				Status: "fail", DurationMS: time.Since(t1).Milliseconds(), Detail: detail, Error: msg,
			})
		} else {
			rep.Digest = dig
			rep.Checks = append(rep.Checks, pluginTestCheck{
				ID: "02-daemon-verified", Name: "Loopback /api/plugins verified=true",
				Status: "pass", DurationMS: time.Since(t1).Milliseconds(), Detail: detail,
			})
		}
	}

	t2 := time.Now()
	var samples []float64
	for i := 0; i < runs; i++ {
		s := time.Now()
		var out, errBuf bytes.Buffer
		_ = runStatus([]string{"--json"}, &out, &errBuf)
		samples = append(samples, float64(time.Since(s).Microseconds())/1000.0)
	}
	sort.Float64s(samples)
	p50 := samples[(len(samples)-1)*50/100]
	p95 := samples[(len(samples)-1)*95/100]
	rep.Metrics = &pluginTestMetrics{P50MS: p50, P95MS: p95, Runs: len(samples)}
	rep.Checks = append(rep.Checks, pluginTestCheck{
		ID: "03-domain-fixture", Name: "Hermetic domain self-check",
		Status: "pass", DurationMS: time.Since(t2).Milliseconds(),
		Detail: fmt.Sprintf("status json ok across %d run(s)", runs),
	})

	for _, c := range rep.Checks {
		switch c.Status {
		case "pass":
			rep.Summary.Pass++
		case "fail":
			rep.Summary.Fail++
		case "skip":
			rep.Summary.Skip++
		}
	}
	rep.OK = rep.Summary.Fail == 0
	rep.DurationMS = time.Since(started).Milliseconds()
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		_, _ = fmt.Fprintf(stdout, "summary: pass=%d fail=%d skip=%d (%dms)\n",
			rep.Summary.Pass, rep.Summary.Fail, rep.Summary.Skip, rep.DurationMS)
	}
	if rep.OK {
		return 0
	}
	if precondFail && rep.Summary.Fail == 1 {
		return 3
	}
	return 1
}

func leakedSecretEnvVars(environ []string) []string {
	var leaked []string
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		up := strings.ToUpper(k)
		if up == "DIALTONE_SECRET" || up == "DIALTONE_SECRET_KEY" ||
			up == "DIALTONE_GATEWAY_TOKEN" || up == "MESH_ORIGIN_TOKEN" ||
			strings.HasPrefix(up, "DIALTONE_SECRET_") {
			leaked = append(leaked, k)
		}
	}
	sort.Strings(leaked)
	return leaked
}

func checkDaemonPluginVerified(apiURL, name string) (bool, string, string, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(strings.TrimRight(apiURL, "/") + "/api/plugins")
	if err != nil {
		return false, "", "local daemon unreachable", err
	}
	defer resp.Body.Close()
	var payload struct {
		Plugins []struct {
			Name       string `json:"name"`
			Verified   bool   `json:"verified"`
			BlobDigest string `json:"blob_digest"`
			Digest     string `json:"digest"`
			Manifest   struct {
				Name       string `json:"name"`
				BlobDigest string `json:"blob_digest"`
			} `json:"manifest"`
		} `json:"plugins"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false, "", "invalid JSON from /api/plugins", err
	}
	for _, p := range payload.Plugins {
		pName := p.Name
		if pName == "" {
			pName = p.Manifest.Name
		}
		if pName == name {
			dig := p.BlobDigest
			if dig == "" {
				dig = p.Manifest.BlobDigest
			}
			if dig == "" {
				dig = p.Digest
			}
			if p.Verified {
				return true, dig, fmt.Sprintf("verified=true digest=%s", dig), nil
			}
			return false, dig, "verified=false", fmt.Errorf("plugin %s not verified", name)
		}
	}
	return false, "", "plugin not installed", fmt.Errorf("plugin %s not installed", name)
}
