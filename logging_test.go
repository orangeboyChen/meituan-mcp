package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogCodes(t *testing.T) {
	if errorCode(errors.New("sensitive-demo")) != "internal_error" || commandName("sensitive-demo") != "unknown" || outcome(result{"status": "sensitive-demo"}) != "ok" {
		t.Fatal("untrusted log field")
	}
	for err, expected := range map[error]string{
		uncertain: "order_outcome_unknown", context.DeadlineExceeded: "timeout",
		context.Canceled: "canceled", logoutUnverified: "logout_unverified", storage: "database_unavailable",
	} {
		if errorCode(err) != expected {
			t.Fatal("incorrect error classification")
		}
	}
	var buf bytes.Buffer
	ctx := context.WithValue(context.Background(), requestLogKey{}, slog.New(slog.NewJSONHandler(&buf, nil)))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	logOperation(canceled, "mcp.tool", "confirm_order", time.Now(), nil, uncertain)
	logOperation(canceled, "cli.call", "search", time.Now(), nil, failed)
	logOperation(ctx, "mcp.tool", "confirm_order", time.Now(), result{"status": "payment_unavailable", "order_id": "sensitive-demo"}, nil)
	logOperation(ctx, "mcp.tool", "login", time.Now(), nil, errors.New("sensitive-demo"))
	for _, code := range []string{"order_outcome_unknown", "canceled", "payment_unavailable", "internal_error"} {
		if !strings.Contains(buf.String(), code) || strings.Contains(buf.String(), "sensitive-demo") {
			t.Fatal("unsafe or missing outcome")
		}
	}
}

func TestGatewayLogs(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	store := testVault(t, command{path, t.TempDir(), nil})
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)
	h := handler(store, "private-demo")
	call := func(key, tool, args string, want int) string {
		body := `{"jsonrpc":"2.0","id":"private-demo","method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
		req := httptest.NewRequest("POST", "/mcp?private-demo", strings.NewReader(body))
		req.Header.Set("X-Request-ID", "private-demo")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		id := w.Header().Get("X-Request-ID")
		if w.Code != want || len(id) != 48 {
			t.Fatal("missing server trace or unexpected response", w.Code)
		}
		return id
	}
	denied := call("other", "hotwords", "{}", 401)
	success := call("private-demo", "hotwords", `{"city_id":1}`, 200)
	rejected := call("private-demo", "confirm_order", `{"confirmed":false,"preview_id":"private-demo"}`, 200)
	ctx := context.WithValue(context.Background(), requestLogKey{}, slog.New(slog.DiscardHandler))
	if _, err := (command{"/nonexistent/fixture", t.TempDir(), nil}).Run(ctx, "private-demo"); err != failed {
		t.Fatal("missing adapter")
	}
	if strings.Contains(buf.String(), "private-demo") || strings.Contains(buf.String(), "sample") {
		t.Fatal("request or result leaked")
	}
	var events []string
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil || entry["duration_ms"] == nil {
			t.Fatal("invalid event")
		}
		id, _ := entry["trace_id"].(string)
		switch id {
		case denied:
			if entry["status"] != float64(401) {
				t.Fatal("missing rejection")
			}
		case success:
			if entry["code"] != nil && entry["code"] != "ok" {
				t.Fatal("unexpected tool failure")
			}
		case rejected:
			if entry["msg"] == "mcp.tool" && entry["code"] != "invalid_arguments" {
				t.Fatal("missing validation code")
			}
		default:
			t.Fatal("trace propagation failed")
		}
		events = append(events, entry["msg"].(string))
	}
	if strings.Join(events, ",") != "http.request,cli.call,mcp.tool,http.request,mcp.tool,http.request" {
		t.Fatal("missing events", events)
	}
}

func TestListenAndHealth(t *testing.T) {
	t.Setenv("LISTEN_ADDR", "")
	if listenAddr() != ":8080" {
		t.Fatal("changed default bind")
	}
	t.Setenv("LISTEN_ADDR", "127.0.0.1:0")
	listener, err := net.Listen("tcp", listenAddr())
	if err != nil {
		t.Fatal(err)
	}
	if !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		t.Fatal("expected a loopback listener")
	}
	server := httptest.NewUnstartedServer(handler(&vault{}, "synthetic"))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/healthz", 204}, {"HEAD", "/healthz", 204}, {"POST", "/healthz", 405},
		{"GET", "/healthz/mcp", 403}, {"POST", "/mcp", 401},
	} {
		req, _ := http.NewRequest(tc.method, server.URL+tc.path, nil)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || len(data) != 0 || res.StatusCode != tc.status || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("unexpected probe response", tc.path, res.StatusCode)
		}
	}
}

func TestChallengeDiagnostics(t *testing.T) {
	var buf bytes.Buffer
	ctx := context.WithValue(context.Background(), requestLogKey{}, slog.New(slog.NewJSONHandler(&buf, nil)))
	for _, tc := range []struct {
		value reply
		err   error
		want  string
	}{
		{reply{}, failed, "command_failed"},
		{reply{Type: "token"}, nil, "cached"},
		{reply{}, nil, "unexpected_type"},
		{reply{Type: "sensitive-demo", URL: "sensitive-demo"}, nil, "unexpected_type"},
		{reply{Type: "auth_link"}, nil, "missing_link"},
		{reply{Type: "auth_link", URL: "http://example.invalid/sensitive-demo"}, nil, "invalid_link"},
		{reply{Type: "auth_link", URL: "https://auth.example.invalid/sensitive-demo"}, nil, "awaiting"},
	} {
		buf.Reset()
		if challengeOutcome(ctx, tc.value, tc.err) != tc.want || strings.Contains(buf.String(), "sensitive-demo") || !strings.Contains(buf.String(), tc.want) {
			t.Fatal("unsafe or incorrect login diagnostic")
		}
	}
}

func TestChallengeRejectionReasons(t *testing.T) {
	for _, tc := range []struct{ raw, reason string }{
		{"http://example.invalid/private-demo", "scheme"},
		{"demo://example.invalid/private-demo", "scheme"},
		{"https:///private-demo", "parse"},
		{"https://example.invalid/%zz?private-demo", "parse"},
		{"https://example.invalid/\\private-demo", "parse"},
		{"https://private-demo@example.invalid", "userinfo"},
		{"https://example.invalid:8443/private-demo", "port"},
	} {
		var buf bytes.Buffer
		ctx := context.WithValue(context.Background(), requestLogKey{}, slog.New(slog.NewJSONHandler(&buf, nil)))
		if challengeOutcome(ctx, reply{Type: "auth_link", URL: tc.raw}, nil) != "invalid_link" {
			t.Fatal("unexpected login outcome", tc.reason)
		}
		var event map[string]any
		if json.Unmarshal(buf.Bytes(), &event) != nil || event["reason"] != tc.reason || event["has_link"] != true ||
			event["type"] != "auth_link" || event["code"] != "invalid_link" || strings.Contains(buf.String(), "private-demo") || strings.Contains(buf.String(), "example.invalid") {
			t.Fatal("unsafe or incorrect challenge reason", tc.reason)
		}
		if _, _, err := cardResult("login", result{"authorization_url": tc.raw}); err != failed {
			t.Fatal("session and card policies differ", tc.reason)
		}
	}
}

func TestStatePairDiagnostics(t *testing.T) {
	dir := t.TempDir()
	v := vault{files: [2]string{"private-demo-a", "private-demo-b"}}
	for _, tc := range []struct{ first, second, code string }{
		{`{"session":"private-demo"}`, "", "file_missing"},
		{`{"session":"private-demo"}`, `private-demo`, "invalid_json"},
		{`{"session":"private-demo"}`, `{"device_token":""}`, "invalid_device"},
		{`{"device_token":"private-demo"}`, `{"device_token":"other"}`, "ambiguous_device"},
		{`{"device_token":"private-demo","other":{"device_token":"different"}}`, `{"state":true}`, "invalid_device"},
		{`{"session":"private-demo"}`, `{"metadata":true}`, "missing_device"},
		{`{"session":null}`, `{"adapter":{"device_token":"private-demo"}}`, "empty"},
	} {
		for i, raw := range []string{tc.first, tc.second} {
			if raw != "" && os.WriteFile(filepath.Join(dir, v.files[i]), []byte(raw), 0600) != nil {
				t.Fatal("fixture setup")
			}
		}
		var buf bytes.Buffer
		ctx := context.WithValue(context.Background(), requestLogKey{}, slog.New(slog.NewJSONHandler(&buf, nil)))
		sealed, err := v.capture(ctx, command{state: dir}, "private-demo")
		if err != credentials || len(sealed) != 0 {
			t.Fatal("unsafe pair accepted", tc.code)
		}
		var line map[string]any
		if json.Unmarshal(buf.Bytes(), &line) != nil || line["msg"] != "session.capture" || line["code"] != tc.code || strings.Contains(buf.String(), "private-demo") || strings.Contains(buf.String(), dir) {
			t.Fatal("unsafe or missing capture classification", tc.code)
		}
	}
}
