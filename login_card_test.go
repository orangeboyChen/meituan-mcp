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
	// The adapter writes the session first in the configured pair, with
	// device state in the other file. Restoration must preserve both names.
	store.files = [2]string{"b.json", "a.json"}
	srv := httptest.NewServer(handler(store, "client"))
	defer srv.Close()
	defer os.Remove(hold)
	client := &http.Client{Timeout: 3 * time.Second}
	login := func() *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"login","arguments":{},"_meta":{"progressToken":"scan"}}}`))
		req.Header.Set("Authorization", "Bearer client")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	fixture := filepath.Join(control, "auth-get-code")
	for _, input := range []string{
		`{"ok":true,"type":"auth_link"}`,
		`{"ok":true,"type":"auth_link","url":"http://demo.invalid/private-demo"}`,
		`{"ok":true,"type":"auth_link","url":"https://demo.invalid:8443/private-demo"}`,
		`{"ok":true,"type":"auth_link","url":"https://demo.invalid/%zz"}`,
	} {
		if os.WriteFile(fixture, []byte(input), 0600) != nil {
			t.Fatal("fixture setup")
		}
		rejected := login()
		var previous struct {
			Result struct {
				Output struct{ Status string } `json:"structuredContent"`
				Meta   json.RawMessage         `json:"_meta"`
			}
		}
		err := json.NewDecoder(rejected.Body).Decode(&previous)
		rejected.Body.Close()
		if err != nil || previous.Result.Output.Status != "failed" || len(previous.Result.Meta) != 0 {
			t.Fatal("rejected challenge should fail without private metadata")
		}
	}
	if os.Remove(fixture) != nil {
		t.Fatal("fixture cleanup")
	}
	res := login()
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
	srv.Close()
	// Use a new database connection and gateway with the same synthetic key.
	reopened, err := openStore(os.Getenv("TEST_DATABASE_URL"), strings.Repeat("A", 43)+"=", store.NamingStrategy.TableName(""))
	if err != nil {
		t.Fatal("cannot reopen fixture")
	}
	pool, _ := reopened.DB.DB()
	defer pool.Close()
	restarted := &vault{reopened, store.cmd, store.files}
	if _, err := restarted.Run(context.Background(), "get-token"); err != nil {
		t.Fatal("device file not restored under the original name")
	}
	srv = httptest.NewServer(handler(restarted, "client"))
	defer srv.Close()
	body.Result.Meta.Link = ""
	probe := login()
	defer probe.Body.Close()
	if json.NewDecoder(probe.Body).Decode(&body) != nil || body.Result.StructuredContent.Status != "authenticated" || body.Result.Meta.Link != "" {
		t.Fatal("restored session triggered a second challenge")
	}
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_products","arguments":{"keyword":"sample","lat":0,"lng":0,"city_id":1}}}`))
	req.Header.Set("Authorization", "Bearer client")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	found, err := client.Do(req)
	if err != nil {
		t.Fatal("search failed after restart")
	}
	defer found.Body.Close()
	var search struct {
		Result struct {
			Output struct{ Products []product } `json:"structuredContent"`
		}
	}
	if json.NewDecoder(found.Body).Decode(&search) != nil || len(search.Result.Output.Products) != 1 || search.Result.Output.Products[0].Selection == "" {
		t.Fatal("authenticated search did not bind a selection")
	}
}
