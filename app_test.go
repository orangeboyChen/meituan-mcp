package main

import (
	"context"
	"encoding/base64"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"strings"
	"testing"
	"time"
)

func TestAppSafety(t *testing.T) {
	for _, bad := range []string{"javascript:alert(0)", "https:///missing-host", "https://name@meituan.com", "https://meituan.com:1111", "https://meituan.com\\x", "https://meituan.com\n"} {
		if httpsLink(bad) {
			t.Fatal("unsafe link")
		}
	}
	for _, bad := range []string{"https://p0.meituan.net/image.jpg?private=mock", "https://p0.meituan.net/qr#private", "https://other.meituan.com/file", "https://p0.meituan.net/%2Fhidden"} {
		if safePhoto(bad) {
			t.Fatal("unsafe artwork")
		}
	}
	if !safePhoto("https://p0.meituan.net/sample.jpg") {
		t.Fatal("valid CDN")
	}
	if _, _, e := cardResult("login", result{"authorization_url": "javascript:demo"}); e != failed {
		t.Fatal("unsafe authorization")
	}
	unsafe := checkoutResult(reply{OrderID: "Demo", PayShortLink: "https://name@example.invalid", PayQRCodeImage: "https://p0.meituan.net/x?private=1"})
	_, _, _ = cardResult("confirm_order", unsafe)
	if unsafe["status"] != "payment_unavailable" || unsafe["payment_url"] != nil || unsafe["payment_qr_image"] != nil {
		t.Fatal("untrusted checkout data")
	}
	detailed := result{"authorization_url": "https://demo.meituan.com/" + strings.Repeat("a", 3500)}
	res, _, err := cardResult("login", detailed)
	if err != nil || len(res.Content) != 1 || res.Meta["authorization_url"] == nil {
		t.Fatal("long link fallback")
	}
	if strings.Contains(shell, "innerHTML") || strings.Contains(shell, "fetch(") || strings.Contains(shell, "eval(") || strings.Contains(shell, "<script src") {
		t.Fatal("unsafe card rendering")
	}
	for _, field := range []string{"ui/notifications/initialized", "ui/notifications/tool-result", "tools/call", "ui/open-link", "ui/notifications/size-changed", "ui/resource-teardown"} {
		if !strings.Contains(shell, field) {
			t.Fatal(field)
		}
	}
}

func TestStatusVisibility(t *testing.T) {
	v := testVault(t, command{})
	l := loginSession{store: v}
	ctx := context.Background()
	a, _ := v.account(ctx)
	other := statusInput{attemptID(newID())}
	if v, err := l.progress(ctx, other); err != nil || v["status"] != "signed_out" {
		t.Fatal("signed out state")
	}
	a.Phase = "awaiting"
	a.Deadline = time.Now().Add(-time.Minute)
	if v.replace(ctx, a.Generation, a) != nil {
		t.Fatal(storage)
	}
	for _, i := range []statusInput{other, {attemptID(a.Generation)}} {
		if out, err := l.progress(ctx, i); err != nil || out["status"] != "expired" {
			t.Fatal("stale authorization")
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.progress(cancelCtx, other); err != storage {
		t.Fatal("canceled read")
	}
	out, _, _ := cardResult("login", result{"authorization_url": "https://demo.meituan.com/"})
	raw, _ := base64.StdEncoding.DecodeString(out.Meta["qr_png_base64"].(string))
	if !strings.HasPrefix(string(raw), "\x89PNG") {
		t.Fatal("invalid QR payload")
	}
}

func TestCheckoutRoutes(t *testing.T) {
	for _, input := range []reply{{}, {PaymentCode: "   "}, {PaymentCode: strings.Repeat("x", 65537)}, {PayShortLink: "http://demo.meituan.com"}} {
		input.OrderID = "Demo"
		out := checkoutResult(input)
		card, _, err := cardResult("confirm_order", out)
		if err != nil || out["status"] != "payment_unavailable" || out["order_id"] != "Demo" || !strings.Contains(card.Content[0].(*mcp.TextContent).Text, "勿重复下单") {
			t.Fatal("missing payment route warning")
		}
	}
	for _, input := range []reply{{PaymentCode: "synthetic"}, {PayShortLink: "https://checkout.example.invalid/manual"}, {PayQRCodeImage: "https://p0.meituan.net/demo.png"}} {
		if checkoutResult(input)["status"] != "unpaid" {
			t.Fatal("valid checkout route rejected")
		}
	}
}

func TestPrivateChallengeIsNotALink(t *testing.T) {
	out := checkoutResult(reply{OrderID: "Sample", PaymentCode: "private-demo", PayShortLink: "https://checkout.example.invalid/p?code=private%2Ddemo", PayQRCodeImage: "https://p0.meituan.net/private-demo.png"})
	card, _, err := cardResult("confirm_order", out)
	if err != nil || out["payment_url"] != nil || out["payment_qr_image"] != nil || strings.Contains(card.Content[0].(*mcp.TextContent).Text, "private") {
		t.Fatal("private challenge duplicated into manual checkout")
	}
}

func TestPaymentMethods(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		response reply
		want     string
	}{
		{reply{AIPay: &on}, ""},
		{reply{AIPay: &on, PaymentCode: "   "}, ""},
		{reply{AIPay: &on, PaymentCode: "demo-private"}, "wechat_pay"},
		{reply{AIPay: &off, PayShortLink: "https://checkout.example.invalid/manual"}, "payment_page"},
		{reply{AIPay: &on, PayQRCodeImage: "https://p0.meituan.net/demo.png"}, "qr_code"},
		{reply{AIPay: &on, PaymentCode: "demo-private", PayShortLink: "https://checkout.example.invalid/manual", PayQRCodeImage: "https://p0.meituan.net/demo.png"}, "wechat_pay,payment_page,qr_code"},
	} {
		tc.response.OrderID = "test"
		out := checkoutResult(tc.response)
		card, _, err := cardResult("confirm_order", out)
		if err != nil {
			t.Fatal("missing fallback")
		}
		var codes []string
		for _, method := range out["payment_methods"].([]paymentMethod) {
			codes = append(codes, method.Code)
		}
		visible := card.Content[0].(*mcp.TextContent).Text
		if strings.Join(codes, ",") != tc.want || strings.Contains(visible, "demo-private") ||
			strings.Contains(visible, "微信支付") != strings.Contains(tc.want, "wechat_pay") {
			t.Fatal("checkout route mismatch", tc.want)
		}
	}
}
