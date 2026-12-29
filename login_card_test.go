package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImmediateLogin(t *testing.T) {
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
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("expected immediate private JSON response")
	}
	var body struct {
		Result struct {
			StructuredContent struct {
				Attempt string `json:"attempt_id"`
				Status  string
			}
			Meta struct {
				PNG  string `json:"qr_png_base64"`
				Link string `json:"authorization_url"`
			} `json:"_meta"`
		}
	}
	if json.NewDecoder(res.Body).Decode(&body) != nil || body.Result.StructuredContent.Status != "awaiting" || !strings.HasPrefix(body.Result.Meta.PNG, "iVBOR") || body.Result.Meta.Link == "" {
		t.Fatal("missing immediate private card")
	}
	progress := loginSession{store: store}
	read := func(want string) {
		t.Helper()
		out, e := progress.progress(context.Background(), statusInput{body.Result.StructuredContent.Attempt})
		if e != nil || out["status"] != want || out["authorization_url"] != nil {
			t.Fatal("unexpected authorization status")
		}
	}
	read("awaiting")
	if os.Remove(hold) != nil {
		t.Fatal("could not release synthetic authorization")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		a, _ := store.account(context.Background())
		if a.Phase == "authenticated" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	read("authenticated")
}
