package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestPublicFields(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		accepted, cached bool
	}{
		{"issue", `{"success":true,"coupon_count":0}`, true, false},
		{"issue", `{"success":true,"cached":true,"coupon_count":4}`, true, true},
		{"issue", `{"success":false,"code":"1014"}`, true, true},
		{"issue", `{"ok":true,"success":false,"coupon_count":1}`, false, false},
		{"issue", `{"success":true}`, false, false},
		{"search", `{"productList":[{"salePrice":"0.00"},{}]}`, true, false},
		{"search", `{"ok":false,"productList":[]}`, false, false},
		{"hotword", `{"hotWords":[]}`, true, false},
		{"check-login", `{"logged":false}`, true, false},
		{"location-by-address", `{"cityId":"1","lat":0,"lng":0}`, true, false},
		{"auth-get-code", `{"ok":true,"type":"auth_link"}`, true, false},
		{"auth-poll-token", `{"ok":false}`, false, false},
		{"order", `{"ok":true,"success":false}`, false, false},
	} {
		var v reply
		if json.Unmarshal([]byte(tc.body), &v) != nil || v.accepted(tc.name) != tc.accepted || v.alreadyClaimed() != tc.cached {
			t.Errorf("contract mismatch for %s", tc.name)
		}
	}
}

func TestPrivateResponse(t *testing.T) {
	w := httptest.NewRecorder()
	private := privateResponse{ResponseWriter: w}
	private.Header().Set("Cache-Control", "no-cache")
	private.WriteHeader(200)
	if private.Unwrap() != w || w.Result().Header.Get("Cache-Control") != "no-store" {
		t.Fatal("response may be cached")
	}
}

func TestOptionalPrice(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{}`, ""},
		{`{"salePrice":null}`, ""},
		{`{"salePrice":"0.00"}`, "0.00"},
		{`{"salePrice":3.75}`, "3.75"},
	} {
		var p product
		if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
			t.Fatal("invalid synthetic product")
		}
		data, err := json.Marshal(p)
		var fields map[string]json.RawMessage
		if err != nil || json.Unmarshal(data, &fields) != nil || string(fields["salePrice"]) != tc.want {
			t.Fatal("incorrect price projection")
		}
	}
}

func TestSessionSignals(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"check-login", `{"ok":false,"error":"NO_TOKEN"}`, loginRequired},
		{"auth-get-code", `{"ok":false,"error":"AUTH_ERROR"}`, failed},
		{"auth-poll-token", `{"ok":false,"error":"POLL_FAILED"}`, authorizationPending},
		{"auth-poll-token", `{"ok":false,"error":"AUTH_ERROR"}`, failed},
	} {
		cli := command{"/bin/sh", dir, []string{"-c", "echo '" + tc.body + "'; exit 1"}}
		v, err := cli.Run(context.Background(), tc.name)
		if err != tc.want || v.Error != "" {
			t.Fatal("unexpected authorization mapping")
		}
	}
}
