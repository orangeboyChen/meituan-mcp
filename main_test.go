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
		parent := httptest.NewServer(handler(command{path, GinkgoT().TempDir(), nil}, "read", "write", true))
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
		Expect(call("read", "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`, 200)).To(ContainSubstring("serverInfo"))
		Expect(call("read", "tools/list", "{}", 200)).NotTo(ContainSubstring("claim_coupons"))
		Expect(call("write", "tools/list", "{}", 200)).To(ContainSubstring("confirm_order"))
		tool := func(key, name, args string) string {
			return call(key, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`, 200)
		}
		Expect(tool("read", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring("error"))
		for name, args := range map[string]string{"search_products": `{"keyword":"sample","address":"Synthetic City"}`, "hotwords": `{"city_id":1}`, "get_login_status": "{}", "start_login": `{"confirmed":true}`, "poll_login": "{}"} {
			Expect(tool("write", name, args)).To(ContainSubstring("structuredContent"), name)
		}
		Expect(tool("read", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring("Sample"))
		Expect(tool("read", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring(`"salePrice":12.50`))
		for _, args := range []string{`{"keyword":"x","address":"demo","lat":0}`, `{"keyword":""}`, `{"keyword":"a"}`} {
			Expect(tool("read", "search_products", args)).To(ContainSubstring("invalid_arguments"))
		}
		for _, name := range []string{"claim_coupons", "start_login", "confirm_order", "prepare_order", "hotwords"} {
			args := map[string]string{"confirm_order": `{"confirmed":false,"preview_id":"x"}`, "prepare_order": `{"product_id":"","poi_id":"","city_id":0,"quantity":0}`, "hotwords": `{"city_id":0}`}[name]
			if args == "" {
				args = `{"confirmed":false}`
			}
			Expect(tool("write", name, args)).To(ContainSubstring("invalid_arguments"))
		}
		Expect(tool("write", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring(`"new_count":1`))
		Expect(tool("write", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring(`"new_count":0`))
		Expect(tool("write", "start_login", `{"confirmed":true}`)).NotTo(ContainSubstring("discarded"))
		Expect(tool("write", "poll_login", "{}")).NotTo(ContainSubstring("discarded"))
		var response struct {
			Result struct {
				StructuredContent struct {
					PreviewID string `json:"preview_id"`
				}
			}
		}
		Expect(json.Unmarshal([]byte(tool("write", "prepare_order", `{"product_id":"A","poi_id":"B","city_id":1,"quantity":2}`)), &response)).To(Succeed())
		args := `{"confirmed":true,"preview_id":"` + response.Result.StructuredContent.PreviewID + `"}`
		Expect(tool("write", "confirm_order", args)).To(ContainSubstring("order_id"))
		Expect(tool("write", "confirm_order", args)).To(ContainSubstring("consumed"))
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
		GinkgoT().Setenv("WRITE_API_KEY", "")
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
