package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
)

func TestService(t *testing.T) { RegisterFailHandler(Fail); RunSpecs(t, "Adapter") }

var _ = Describe("Gateway", func() {
	It("uses independent HTTP requests for discovery and execution", func() {
		path, _ := filepath.Abs("fake.sh")
		state := GinkgoT().TempDir()
		parent := httptest.NewServer(handler(command{path, state, nil}, "client"))
		defer parent.Close()
		call := func(key, method, params string, status int) string {
			req, _ := http.NewRequest("POST", parent.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			res, e := http.DefaultClient.Do(req)
			Expect(e).NotTo(HaveOccurred())
			defer res.Body.Close()
			Expect(res.StatusCode).To(Equal(status))
			if status == 200 {
				Expect(res.Header.Get("Cache-Control")).To(Equal("no-store"))
			}
			if status == 401 {
				Expect(res.Header.Get("WWW-Authenticate")).To(Equal("Bearer"))
			}
			if status != 200 {
				return ""
			}
			var body json.RawMessage
			Expect(json.NewDecoder(res.Body).Decode(&body)).To(Succeed())
			return string(body)
		}
		for _, method := range []string{"GET", "POST"} {
			req, _ := http.NewRequest(method, parent.URL+"/mcp", nil)
			if method == "POST" {
				req.Header.Set("Origin", "https://example.invalid")
			}
			res, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			res.Body.Close()
			Expect(res.StatusCode).To(BeNumerically(">=", 400))
		}
		call("bad", "tools/list", "{}", 401)
		Expect(call("client", "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`, 200)).To(ContainSubstring("serverInfo"))
		var listed struct {
			Result struct{ Tools []struct{ Name string } }
		}
		Expect(json.Unmarshal([]byte(call("client", "tools/list", "{}", 200)), &listed)).To(Succeed())
		var names []string
		for _, item := range listed.Result.Tools {
			names = append(names, item.Name)
		}
		Expect(names).To(ConsistOf("check_login", "search_products", "hotwords", "claim_coupons", "prepare_order", "confirm_order"))
		call("bad", "tools/call", `{"name":"claim_coupons","arguments":{"confirmed":true}}`, 401)
		tool := func(key, name, args string) string {
			return call(key, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`, 200)
		}
		Expect(tool("client", "search_products", `{"keyword":"expired","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring("Call check_login"))
		link := tool("client", "check_login", "{}")
		Expect(link).To(ContainSubstring("authorization_url"))
		Expect(link).To(ContainSubstring("image/png"))
		Expect(link).To(ContainSubstring("iVBOR"))
		Expect(link).NotTo(ContainSubstring("discarded"))
		Expect(call("client", "tools/list", "{}", 200)).NotTo(ContainSubstring("poll_login"))
		for marker, want := range map[string]string{"mock-pending": "authorization_required", "mock-error": "cli_failure"} {
			file := filepath.Join(state, marker)
			Expect(os.WriteFile(file, nil, 0600)).To(Succeed())
			response := tool("client", "check_login", "{}")
			Expect(response).To(ContainSubstring(want))
			if marker == "mock-pending" {
				Expect(response).To(ContainSubstring("image/png"))
			}
			Expect(os.Remove(file)).To(Succeed())
		}
		Expect(tool("client", "check_login", "{}")).To(ContainSubstring("logged_in"))
		Expect(tool("client", "check_login", "{}")).To(ContainSubstring(`"completed":true`))
		for name, args := range map[string]string{"search_products": `{"keyword":"sample","address":"Synthetic City"}`, "hotwords": `{"city_id":1}`} {
			Expect(tool("client", name, args)).To(ContainSubstring("structuredContent"), name)
		}
		Expect(tool("client", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring("Sample"))
		Expect(tool("client", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring(`"salePrice":12.50`))
		first := tool("client", "search_products", `{"keyword":"sample","address":"Synthetic City"}`)
		Expect(first).To(ContainSubstring(`"is_last_page":false`))
		Expect(first).To(ContainSubstring(`"request_id":"R"`))
		next := tool("client", "search_products", `{"keyword":"sample","lat":0,"lng":0,"city_id":1,"page":2,"page_size":5,"query_id":"Q","request_id":"R","max_distance_km":15}`)
		Expect(next).To(ContainSubstring(`"is_last_page":true`))
		Expect(next).To(ContainSubstring(`"request_id":"R2"`))
		Expect(next).To(ContainSubstring(`"page_size":5`))
		Expect(next).NotTo(ContainSubstring(`"salePrice":`))
		for _, fields := range []string{`"page":0`, `"page":2`, `"page":2,"request_id":"R"`, `"page":2,"query_id":"Q"`, `"page":2,"query_id":"--flag","request_id":"R"`, `"page":2,"query_id":"Q","request_id":"a b"`, `"page":1,"request_id":"R"`, `"page_size":0`, `"page_size":2147483648`, `"page":2147483648`, `"max_distance_km":0`, `"max_distance_km":999`, `"max_distance_km":-0.01`} {
			Expect(tool("client", "search_products", `{"keyword":"sample","address":"Synthetic City",`+fields+"}")).To(ContainSubstring("invalid_arguments"))
		}
		for _, args := range []string{`{"keyword":"x","address":"demo","lat":0}`, `{"keyword":""}`, `{"keyword":"a"}`} {
			Expect(tool("client", "search_products", args)).To(ContainSubstring("invalid_arguments"))
		}
		for _, name := range []string{"claim_coupons", "confirm_order", "prepare_order", "hotwords"} {
			args := map[string]string{"confirm_order": `{"confirmed":false,"preview_id":"x"}`, "prepare_order": `{"product_id":"","poi_id":"","city_id":0,"quantity":0}`, "hotwords": `{"city_id":0}`}[name]
			if args == "" {
				args = `{"confirmed":false}`
			}
			Expect(tool("client", name, args)).To(ContainSubstring("invalid_arguments"))
		}
		Expect(tool("client", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring(`"new_count":1`))
		Expect(tool("client", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring(`"new_count":0`))
		Expect(call("client", "tools/list", "{}", 200)).NotTo(ContainSubstring("start_login"))
		Expect(tool("client", "check_login", "{}")).NotTo(ContainSubstring("discarded"))
		marker := filepath.Join(state, "mock-unsupported")
		Expect(os.WriteFile(marker, nil, 0600)).To(Succeed())
		Expect(tool("client", "prepare_order", `{"product_id":"A","poi_id":"B","city_id":1,"quantity":2}`)).To(ContainSubstring("orders_unsupported"))
		Expect(os.Remove(marker)).To(Succeed())
		var response struct {
			Result struct {
				StructuredContent struct {
					PreviewID string `json:"preview_id"`
				}
			}
		}
		Expect(json.Unmarshal([]byte(tool("client", "prepare_order", `{"product_id":"A","poi_id":"B","city_id":1,"quantity":2}`)), &response)).To(Succeed())
		args := `{"confirmed":true,"preview_id":"` + response.Result.StructuredContent.PreviewID + `"}`
		Expect(tool("client", "confirm_order", args)).To(ContainSubstring("order_id"))
		Expect(tool("client", "confirm_order", args)).To(ContainSubstring("consumed"))
	})
	It("fails closed on broken dependencies", func() {
		m := NewMockrunner(gomock.NewController(GinkgoT()))
		m.EXPECT().Run(gomock.Any(), gomock.Any()).Return(reply{}, failed).AnyTimes()
		b := service{runner: m, previews: map[string]pending{"x": {expires: time.Now().Add(time.Minute)}}}
		ctx := context.Background()
		_, e := b.prepare(ctx, purchase{"A", "B", 1, 1})
		Expect(e).To(HaveOccurred())
		_, e = b.confirm(ctx, confirmation{"x", true})
		Expect(e).To(HaveOccurred())
		_, e = b.search(ctx, input{Keyword: "a", Address: "demo"})
		Expect(e).To(HaveOccurred())
		for _, p := range []string{"/missing", "/usr/bin/false", "/usr/bin/true"} {
			_, e = (command{p, os.TempDir(), nil}).Run(ctx)
			Expect(e).To(HaveOccurred())
		}
		GinkgoT().Setenv("API_KEY", strings.Repeat("a", 32))
		GinkgoT().Setenv("CLI_COMMAND", "/fake")
		GinkgoT().Setenv("CLI_STATE", GinkgoT().TempDir())
		GinkgoT().Setenv("CLI_ARGS", "bad")
		Expect(run()).To(HaveOccurred())
		b.previews = map[string]pending{"old": {}}
		path, _ := filepath.Abs("fake.sh")
		b.runner = command{path, GinkgoT().TempDir(), nil}
		_, e = b.prepare(ctx, purchase{"A", "B", 1, 1})
		Expect(e).NotTo(HaveOccurred())
		Expect(b.previews).To(HaveLen(1))
		for n := range 256 {
			b.previews[strconv.Itoa(n)] = pending{expires: time.Now().Add(time.Minute)}
		}
		_, e = b.prepare(ctx, purchase{"A", "B", 1, 1})
		Expect(e).To(HaveOccurred())
		GinkgoT().Setenv("API_KEY", "")
		Expect(run()).To(HaveOccurred())
	})
})

func TestLoginRecovery(t *testing.T) {
	cli := NewMockrunner(gomock.NewController(t))
	session := &loginSession{cli: cli, gate: make(chan struct{}, 1), link: "https://expired.invalid/", expires: time.Now().Add(-time.Second)}
	ctx := context.Background()
	check := func() (result, error) { return session.check(ctx, struct{}{}) }
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	session.gate <- struct{}{}
	if _, err := session.check(canceled, struct{}{}); err != failed {
		t.Fatal("blocked login ignored cancellation")
	}
	<-session.gate
	for _, bad := range []reply{{Type: "auth_link", URL: "http://example.invalid/"}, {Type: "auth_link", URL: "https://demo@example.invalid/"}} {
		cli.EXPECT().Run(ctx, "auth-get-code").Return(bad, nil)
		if _, err := check(); err != failed {
			t.Fatal("accepted unsafe link")
		}
	}
	cli.EXPECT().Run(ctx, "auth-get-code").Return(reply{}, failed)
	if _, err := check(); err != failed {
		t.Fatal("expected adapter failure")
	}
	const link = "https://example.invalid/new"
	gomock.InOrder(
		cli.EXPECT().Run(ctx, "auth-get-code").Return(reply{Type: "auth_link", URL: link}, nil),
		cli.EXPECT().Run(ctx, "auth-poll-token").Return(reply{}, loginRequired),
	)
	done := make(chan bool, 2)
	for range 2 {
		go func() {
			out, err := check()
			done <- err == nil && out["authorization_url"] == link
		}()
	}
	for range 2 {
		if !<-done {
			t.Error("concurrent requests must share a single link")
		}
	}
}

func TestBoundOrder(t *testing.T) {
	cli := NewMockrunner(gomock.NewController(t))
	b := service{runner: cli, previews: map[string]pending{}}
	ctx := context.Background()
	selection := purchase{"A", "B", 1, 2}
	q := quote{Binding: "atomic_v1", CityID: 1, Quantity: 2, ProductID: "A", PoiID: "B", ProductName: "Sample", PoiName: "Demo", Total: "2.00", Currency: "CNY", Validity: "one day", Reference: "R"}
	for _, change := range []func(*quote){
		func(v *quote) { v.Binding = "" },
		func(v *quote) { v.ProductID = "Other" },
		func(v *quote) { v.PoiID = "Other" },
		func(v *quote) { v.Quantity = 1 },
		func(v *quote) { v.CityID = 2 },
		func(v *quote) { v.Total = "" },
		func(v *quote) { v.Reference = "" },
	} {
		bad := q
		change(&bad)
		cli.EXPECT().Run(ctx, "quote", "--product-id", "A", "--poi-id", "B", "--city-id", "1", "--quantity", "2").Return(reply{Quote: &bad}, nil)
		if _, err := b.prepare(ctx, selection); err == nil || len(b.previews) != 0 {
			t.Fatal("unsafe preview issued")
		}
	}
	cli.EXPECT().Run(ctx, "quote", "--product-id", "A", "--poi-id", "B", "--city-id", "1", "--quantity", "2").Return(reply{Quote: &q}, nil)
	out, err := b.prepare(ctx, selection)
	if err != nil {
		t.Fatal(err)
	}
	id := out["preview_id"].(string)
	if _, err = b.confirm(ctx, confirmation{id, false}); err != invalid {
		t.Fatal("missing consent")
	}
	cli.EXPECT().Run(ctx, "order", "--product-id", "A", "--poi-id", "B", "--city-id", "1", "--quantity", "2", "--reference", "R", "--total", "2.00", "--idempotency-key", id).Return(reply{}, loginRequired).Times(1)
	if _, err = b.confirm(ctx, confirmation{id, true}); err == nil || !strings.Contains(err.Error(), "order_outcome_unknown") {
		t.Fatal("ambiguous outcome must stop execution")
	}
	if _, err = b.confirm(ctx, confirmation{id, true}); err == nil || err.Error() != "invalid_or_consumed_preview" {
		t.Fatal("replayed preview")
	}
}
