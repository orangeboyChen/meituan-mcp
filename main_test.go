package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		control := GinkgoT().TempDir()
		store := testVault(GinkgoT(), command{path, state, []string{control}})
		parent := httptest.NewServer(handler(store, "client"))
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
			if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
				scanner := bufio.NewScanner(res.Body)
				for scanner.Scan() {
					line := scanner.Text()
					if strings.HasPrefix(line, "data:") && strings.Contains(line, `"id":`) {
						return strings.TrimSpace(strings.TrimPrefix(line, "data:"))
					}
				}
				Fail("no final SSE result")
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
		Expect(names).To(ConsistOf("login", "check_login", "search_products", "hotwords", "claim_coupons", "prepare_order", "confirm_order"))
		for _, method := range []string{"resources/list", "resources/read"} {
			call("bad", method, `{"uri":"ui://meituan/account/v1.html"}`, 401)
		}
		var resources struct {
			Result struct {
				Resources []struct{ URI, MIMEType string }
			}
		}
		Expect(json.Unmarshal([]byte(call("client", "resources/list", "{}", 200)), &resources)).To(Succeed())
		Expect(resources.Result.Resources).To(HaveLen(5))
		list := call("client", "tools/list", "{}", 200)
		for _, hint := range []string{"location_source", "current_location", "area", "nearby", "Never guess"} {
			Expect(list).To(ContainSubstring(hint))
		}
		for _, r := range resources.Result.Resources {
			Expect(r.MIMEType).To(Equal(appType))
			Expect(list).To(ContainSubstring(`"resourceUri":"` + r.URI + `"`))
			var loaded struct {
				Result struct {
					Contents []struct {
						URI, MIMEType, Text string
						Meta                map[string]any `json:"_meta"`
					}
				}
			}
			Expect(json.Unmarshal([]byte(call("client", "resources/read", `{"uri":"`+r.URI+`"}`, 200)), &loaded)).To(Succeed())
			Expect(loaded.Result.Contents).To(HaveLen(1))
			html := loaded.Result.Contents[0]
			Expect(html.URI).To(Equal(r.URI))
			Expect(html.MIMEType).To(Equal(appType))
			Expect(html.Meta).To(HaveKey("ui"))
			Expect(html.Text).To(ContainSubstring("ui/initialize"))
			Expect(html.Text).NotTo(ContainSubstring("auth.example.invalid"))
			Expect(html.Text).NotTo(ContainSubstring("__HASH__"))
		}
		call("bad", "tools/call", `{"name":"claim_coupons","arguments":{"confirmed":true}}`, 401)
		tool := func(key, name, args string) string {
			return call(key, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`, 200)
		}
		Expect(tool("client", "search_products", `{"keyword":"expired","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring("Call login"))
		link := tool("client", "login", "{}")
		Expect(link).To(ContainSubstring("authorization_url"))
		Expect(link).NotTo(ContainSubstring("check_after_seconds"))
		var app struct {
			Result struct {
				StructuredContent struct {
					Attempt string `json:"attempt_id"`
				}
			}
		}
		Expect(json.Unmarshal([]byte(link), &app)).To(Succeed())
		Expect(app.Result.StructuredContent.Attempt).NotTo(BeEmpty())
		Expect(tool("client", "check_login", `{"attempt_id":"bad!"}`)).To(ContainSubstring("invalid_arguments"))
		Expect(link).To(ContainSubstring("image/png"))
		Expect(link).To(ContainSubstring("iVBOR"))
		Expect(link).NotTo(ContainSubstring("discarded"))
		Expect(call("client", "tools/list", "{}", 200)).NotTo(ContainSubstring("poll_login"))
		// The tokenless compatibility path returns immediately. Wait for the
		// synthetic worker directly, then model one explicit user resumption.
		Eventually(func() string { a, _ := store.account(context.Background()); return a.Phase }, 3*time.Second, 25*time.Millisecond).Should(Equal("authenticated"))
		Expect(tool("client", "check_login", `{"attempt_id":"`+app.Result.StructuredContent.Attempt+`"}`)).To(ContainSubstring("authenticated"))
		Expect(tool("client", "login", "{}")).To(ContainSubstring(`"completed":true`))
		for name, args := range map[string]string{"search_products": `{"keyword":"sample","address":"Synthetic City"}`, "hotwords": `{"city_id":1}`} {
			Expect(tool("client", name, args)).To(ContainSubstring("structuredContent"), name)
		}
		Expect(tool("client", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring("Sample"))
		Expect(tool("client", "search_products", `{"keyword":"a","lat":0,"lng":0,"city_id":1}`)).To(ContainSubstring(`"salePrice":12.50`))
		for _, tc := range []struct{ fields, source, label string }{
			{`"lat":0,"lng":0,"city_id":1`, "coordinates", "指定坐标"},
			{`"location_source":"current_location","lat":0.000123,"lng":0.000456,"city_id":1`, "current_location", "当前位置"},
			{`"address":"Synthetic City Demo Square"`, "address", "地址定位"},
			{`"location_source":"area","address":"Synthetic City Demo District"`, "area", "区域定位点"},
		} {
			body := tool("client", "search_products", `{"keyword":"sample",`+tc.fields+`}`)
			Expect(body).To(ContainSubstring(`"location_source":"` + tc.source + `"`))
			Expect(body).To(ContainSubstring(tc.label))
			for _, hidden := range []string{"0.000123", "0.000456", "Synthetic City", "Demo District"} {
				Expect(body).NotTo(ContainSubstring(hidden))
			}
		}
		for _, fields := range []string{`"location_source":"current_location"`, `"location_source":"current_location","address":"Synthetic City Demo District"`, `"city_id":1,"location_source":"current_location","lat":0`, `"location_source":"area"`} {
			Expect(tool("client", "search_products", `{"keyword":"sample",`+fields+`}`)).To(ContainSubstring("location_required"))
		}
		first := tool("client", "search_products", `{"keyword":"sample","address":"Synthetic City"}`)
		Expect(first).To(ContainSubstring(`"is_last_page":false`))
		var offerResponse struct {
			Result struct {
				Content           []struct{ Text string }
				StructuredContent struct{ Products []product }
			}
		}
		Expect(json.Unmarshal([]byte(first), &offerResponse)).To(Succeed())
		Expect(offerResponse.Result.Content).To(HaveLen(1))
		Expect(len(offerResponse.Result.Content[0].Text)).To(BeNumerically("<", 80))
		Expect(offerResponse.Result.StructuredContent.Products[0].ImageURL).To(HavePrefix("https://p0.meituan.net/"))
		Expect(first).To(ContainSubstring(`"request_id":"R"`))
		next := tool("client", "search_products", `{"keyword":"sample","lat":0,"lng":0,"city_id":1,"page":2,"page_size":5,"query_id":"Q","request_id":"R","max_distance_km":15}`)
		Expect(next).To(ContainSubstring(`"is_last_page":true`))
		Expect(next).To(ContainSubstring(`"request_id":"R2"`))
		Expect(next).To(ContainSubstring(`"page_size":5`))
		Expect(next).NotTo(ContainSubstring(`"salePrice":`))
		longInput, err := json.Marshal(map[string]any{
			"keyword": strings.Repeat("a", 300), "address": strings.Repeat("b", 300),
			"page_size": 2147483648, "max_distance_km": 1200,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(tool("client", "search_products", string(longInput))).To(ContainSubstring("Sample"))
		for _, fields := range []string{`"page":0`, `"page":2`, `"page":2,"request_id":"R"`, `"page":2,"query_id":"Q"`, `"page":2,"query_id":"--flag","request_id":"R"`, `"page":2,"query_id":"Q","request_id":"a b"`, `"page":1,"request_id":"R"`, `"page_size":0`, `"max_distance_km":0`, `"max_distance_km":-0.01`} {
			Expect(tool("client", "search_products", `{"keyword":"sample","address":"Synthetic City",`+fields+"}")).To(ContainSubstring("invalid_arguments"))
		}
		for _, args := range []string{`{"keyword":"x","address":"demo","lat":0}`, `{"keyword":""}`, `{"keyword":"a"}`} {
			Expect(tool("client", "search_products", args)).To(ContainSubstring("invalid_arguments"))
		}
		for _, name := range []string{"claim_coupons", "confirm_order", "prepare_order", "hotwords"} {
			args := map[string]string{"confirm_order": `{"confirmed":false,"preview_id":"x"}`, "prepare_order": `{"selection_id":"","quantity":0}`, "hotwords": `{"city_id":0}`}[name]
			if args == "" {
				args = `{"confirmed":false}`
			}
			Expect(tool("client", name, args)).To(ContainSubstring("invalid_arguments"))
		}
		claimed := tool("client", "claim_coupons", `{"confirmed":true}`)
		Expect(claimed).To(ContainSubstring(`"new_count":1`))
		Expect(claimed).To(ContainSubstring("Demo"))
		Expect(claimed).To(ContainSubstring("Sample discount"))
		Expect(claimed).To(ContainSubstring("one day"))
		Expect(tool("client", "claim_coupons", `{"confirmed":true}`)).To(ContainSubstring(`"new_count":0`))
		Expect(call("client", "tools/list", "{}", 200)).NotTo(ContainSubstring("start_login"))
		Expect(tool("client", "login", "{}")).NotTo(ContainSubstring("discarded"))
		var search struct {
			Result struct{ StructuredContent struct{ Products []product } }
		}
		Expect(json.Unmarshal([]byte(first), &search)).To(Succeed())
		selection := search.Result.StructuredContent.Products[0].Selection
		Expect(selection).NotTo(BeEmpty())
		var response struct {
			Result struct {
				StructuredContent struct {
					PreviewID string `json:"preview_id"`
				}
			}
		}
		Expect(json.Unmarshal([]byte(tool("client", "prepare_order", `{"selection_id":"`+selection+`","quantity":2}`)), &response)).To(Succeed())
		args := `{"preview_id":"` + response.Result.StructuredContent.PreviewID + `"}`
		submitted := tool("client", "confirm_order", args)
		for _, field := range []string{"order_id", "payment_url", "payment_qr_image", "unpaid"} {
			Expect(submitted).To(ContainSubstring(field))
		}
		Expect(submitted).To(ContainSubstring("payment_methods"))
		Expect(submitted).To(ContainSubstring("付款页"))
		Expect(submitted).To(ContainSubstring("扫码付款"))
		Expect(submitted).NotTo(ContainSubstring("微信支付"))
		Expect(submitted).NotTo(ContainSubstring("synthetic"))
		Expect(tool("client", "confirm_order", args)).To(ContainSubstring("consumed"))
		// Exercise the private handoff through the same authenticated HTTP path.
		for op, data := range map[string]string{
			"check-wx-ai-pay": `{"ok":true,"useWxAIPay":true}`,
			"order":           `{"ok":true,"success":true,"useWxAIPay":true,"orderId":"DemoWx","WeixinPay-Required":"demo-private"}`,
			"search":          `{"ok":true,"success":true,"requestId":"DemoWx","productList":[{"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo"}]}`,
		} {
			Expect(os.WriteFile(filepath.Join(control, op), []byte(data), 0600)).To(Succeed())
		}
		// Fail any geocoding attempt: a real fix must go directly to search.
		Expect(os.WriteFile(filepath.Join(control, "location-by-address"), []byte(`{"ok":false}`), 0600)).To(Succeed())
		host := tool("client", "search_products", `{"keyword":"sample","location_source":"current_location","lat":0.000123,"lng":0.000456,"city_id":1}`)
		Expect(host).To(ContainSubstring(`"location_source":"current_location"`))
		search.Result.StructuredContent.Products = nil
		Expect(json.Unmarshal([]byte(host), &search)).To(Succeed())
		Expect(search.Result.StructuredContent.Products).To(HaveLen(1))
		id := search.Result.StructuredContent.Products[0].Selection
		Expect(json.Unmarshal([]byte(tool("client", "prepare_order", `{"selection_id":"`+id+`","quantity":1}`)), &response)).To(Succeed())
		order := tool("client", "confirm_order", `{"preview_id":"`+response.Result.StructuredContent.PreviewID+`"}`)
		var handoff struct {
			Result struct {
				Content           []struct{ Text string }
				StructuredContent struct {
					Methods []paymentMethod `json:"payment_methods"`
					Status  string
				}
			}
		}
		Expect(json.Unmarshal([]byte(order), &handoff)).To(Succeed())
		Expect(handoff.Result.StructuredContent.Status).To(Equal("unpaid"))
		Expect(handoff.Result.StructuredContent.Methods).To(Equal([]paymentMethod{{"wechat_pay", "微信支付"}}))
		Expect(handoff.Result.Content).To(HaveLen(1))
		Expect(handoff.Result.Content[0].Text).To(ContainSubstring("微信支付"))
		Expect(handoff.Result.Content[0].Text).NotTo(ContainSubstring("demo-private"))

	})
	It("asks for a missing nearby fix before geocoding", func() {
		b := service{runner: NewMockrunner(gomock.NewController(GinkgoT()))}
		for _, in := range []input{
			{Keyword: "sample"},
			{Keyword: "sample", Address: "Demo Area", LocationSource: "current_location"},
			{Keyword: "sample", City: 1, LocationSource: "coordinates"},
		} {
			_, err := b.search(context.Background(), in)
			Expect(err).To(MatchError(locationNeeded))
		}
	})
	It("fails closed on broken dependencies", func() {
		m := NewMockrunner(gomock.NewController(GinkgoT()))
		m.EXPECT().Run(gomock.Any(), gomock.Any()).Return(reply{}, failed).AnyTimes()
		b := service{runner: m}
		ctx := context.Background()
		_, e := b.search(ctx, input{Keyword: "a", Address: "demo"})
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
		GinkgoT().Setenv("API_KEY", "")
		Expect(run()).To(HaveOccurred())
	})
})
