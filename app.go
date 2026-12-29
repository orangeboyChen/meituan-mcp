package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skip2/go-qrcode"
)

//go:embed app.html
var shell string

const appType = "text/html;profile=mcp-app"

var cards = map[string]string{
	"login":           "account",
	"search_products": "offers",
	"claim_coupons":   "coupons",
	"prepare_order":   "preview",
	"confirm_order":   "checkout",
}
var artwork = []string{"https://img.meituan.net", "https://p0.meituan.net", "https://p1.meituan.net", "https://p2.meituan.net"}

func cardURI(view string) string { return "ui://meituan/" + view + "/v1.html" }
func toolUI(name string) mcp.Meta {
	if name == "check_login" {
		return mcp.Meta{"ui": result{"visibility": []string{"app"}}}
	}
	view, ok := cards[name]
	if !ok {
		return nil
	}
	uri := cardURI(view)
	return mcp.Meta{"ui": result{"resourceUri": uri, "visibility": []string{"model", "app"}}, "openai/outputTemplate": uri}
}
func registerApps(s *mcp.Server) {
	_, script, _ := strings.Cut(shell, "<script>")
	script, _, _ = strings.Cut(script, "</script>")
	digest := sha256.Sum256([]byte(script))
	for _, view := range cards {
		uri := cardURI(view)
		domains := []string{}
		if view == "offers" || view == "checkout" {
			domains = artwork
		}
		ui := mcp.Meta{"ui": result{"prefersBorder": true, "csp": result{"connectDomains": []string{}, "resourceDomains": domains, "frameDomains": []string{}}}}
		html := strings.NewReplacer("__VIEW__", view, "__HASH__", base64.StdEncoding.EncodeToString(digest[:]), "__IMAGES__", strings.Join(domains, " ")).Replace(shell)
		s.AddResource(&mcp.Resource{URI: uri, Name: "Meituan " + view, MIMEType: appType, Meta: ui}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: appType, Text: html, Meta: ui}}}, nil
		})
	}
}

func businessLink(raw string) bool {
	return linkRejection(raw) == ""
}

// Only return fixed categories. Parse errors can include the entire input.
func linkRejection(raw string) string {
	if strings.ContainsAny(raw, "\\\r\n\t") {
		return "parse"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "parse"
	}
	if u.Scheme != "https" {
		return "scheme"
	}
	if u.Hostname() == "" {
		return "parse"
	}
	if u.User != nil {
		return "userinfo"
	}
	if u.Port() != "" && u.Port() != "443" {
		return "port"
	}
	h := strings.ToLower(u.Hostname())
	for _, domain := range []string{"meituan.com", "meituan.net", "dianping.com"} {
		if h == domain || strings.HasSuffix(h, "."+domain) {
			return ""
		}
	}
	return "host"
}

func safePhoto(raw string) bool {
	if !businessLink(raw) {
		return false
	}
	u, _ := url.Parse(raw)
	if u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.ForceQuery {
		return false
	}
	for _, origin := range artwork {
		if raw == origin+u.Path {
			return true
		}
	}
	return false
}

// Keep private fields in the per-call result. Never interpolate them into
// cached resources or copy structured output into a second text block.
func cardResult(name string, out result) (*mcp.CallToolResult, any, error) {
	if cards[name] == "" {
		return nil, out, nil
	}
	text := "请查看卡片"
	res := &mcp.CallToolResult{}
	switch name {
	case "login":
		text = map[any]string{"authenticated": "已登录", "signed_out": "已退出", "failed": "授权失败", "expired": "二维码已过期"}[out["status"]]
		if text == "" {
			text = "请登录美团"
		}
		if link, ok := out["authorization_url"].(string); ok {
			delete(out, "authorization_url")
			if !businessLink(link) {
				return nil, nil, failed
			}
			res.Meta = mcp.Meta{"authorization_url": link}
			text = "请私下扫码或打开 " + link
			if png, err := qrcode.Encode(link, qrcode.Medium, -6); err == nil {
				res.Meta["qr_png_base64"] = base64.StdEncoding.EncodeToString(png)
				res.Content = append(res.Content, &mcp.ImageContent{MIMEType: "image/png", Data: png})
			}
		}
	case "search_products":
		text = fmt.Sprintf("找到 %d 个团购", len(out["products"].([]product)))
	case "claim_coupons":
		text = fmt.Sprintf("新领 %v 张券", out["new_count"])
	case "prepare_order":
		text = "请核对商品、门店、数量和参考价，确认后才创建待付款订单。"
	case "confirm_order":
		text = "已创建待付款订单，请核对最终金额后自行付款。"
		if out["status"] == "payment_unavailable" {
			text = fmt.Sprintf("订单 %v 暂无可用付款入口，请到美团订单列表核实，勿重复下单。", out["order_id"])
		} else if out["WeixinPay-Required"] != nil {
			text = "订单待付款。请先在美团核对实付金额，付款需另行确认。"
		}
		if link, ok := out["payment_url"].(string); ok {
			text += " " + link
		}
	}
	res.Content = append([]mcp.Content{&mcp.TextContent{Text: text}}, res.Content...)
	return res, out, nil
}
