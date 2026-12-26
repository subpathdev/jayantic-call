package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestNewAppFailsOnBadConfig(t *testing.T) {
	if _, err := newApp(env(map[string]string{}), &bytes.Buffer{}); err == nil {
		t.Error("no backend URL accepted")
	}
	_, err := newApp(env(map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_DEV_KEY_FILE": "/does/not/exist"}), &bytes.Buffer{})
	if err == nil {
		t.Error("missing dev key file accepted")
	}
}

func TestServeHealthAuthAndShutdown(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "dev.key")
	if err := os.WriteFile(keyFile, []byte("dev-key-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a, err := newApp(env(map[string]string{"CALL_BACKEND_URL": "http://127.0.0.1:1", "CALL_DEV_KEY_FILE": keyFile}), &logs)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adminLn, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.serveOn(ctx, ln, adminLn) }()
	base := "http://" + ln.Addr().String()
	admin := "http://" + adminLn.Addr().String()

	// No keep-alive: an unused pooled connection would count as active until the grace period ends.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get(admin + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	resp.Body.Close()

	// The refused upgrade shows up on the admin port, which the call port does not expose.
	resp, err = client.Get(base + "/metrics")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("metrics on the call port: %v %v", resp, err)
	}
	resp.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, base+"/v1/call", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "jayantic.call.v1")
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %v %v", resp, err)
	}
	resp.Body.Close()

	resp, err = client.Get(admin + "/metrics")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics: %v %v", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{`jayantic_call_upgrades_rejected_total{reason="no_token"} 1`, "go_goroutines", "process_cpu_seconds_total"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics lack %q", want)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no graceful shutdown")
	}
	if !strings.Contains(logs.String(), "development validator is ON") {
		t.Error("the dev validator must announce itself in the log")
	}
	if strings.Contains(logs.String(), "dev-key-123") {
		t.Error("the key leaked into the log")
	}
}

func TestDevValidatorIsOffByDefault(t *testing.T) {
	var logs bytes.Buffer
	if _, err := newApp(env(map[string]string{"CALL_BACKEND_URL": "http://x"}), &logs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "development validator") {
		t.Error("development validator on without a key file")
	}
}
