package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoginStream(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	control := t.TempDir()
	hold := filepath.Join(control, "hold")
	if os.WriteFile(hold, nil, 0600) != nil {
		t.Fatal("fixture setup")
	}
	store := testVault(t, command{path, t.TempDir(), []string{control}})
	srv := httptest.NewServer(handler(store, "client"))
	defer srv.Close()
	defer os.Remove(hold)
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"login","arguments":{},"_meta":{"progressToken":"scan"}}}`))
	req.Header.Set("Authorization", "Bearer client")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("expected private event stream")
	}
	scanner := bufio.NewScanner(res.Body)
	next := func() string {
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), "data:"); ok && json.Valid([]byte(line)) {
				return line
			}
		}
		t.Fatal("missing streamed event")
		return ""
	}
	start := next()
	for _, part := range []string{"notifications/progress", `"progressToken":"scan"`, "authorization_url", "qr_png_base64", "iVBOR", "https://example.invalid/"} {
		if !strings.Contains(start, part) {
			t.Fatal("incomplete authorization notification: " + part)
		}
	}
	if os.Remove(hold) != nil {
		t.Fatal("could not release synthetic authorization")
	}
	final := next()
	if !strings.Contains(final, `"id":3`) || !strings.Contains(final, "authenticated") || strings.Contains(final, "authorization_url") || strings.Contains(final, "discarded") {
		t.Fatal("unexpected final event")
	}
}
