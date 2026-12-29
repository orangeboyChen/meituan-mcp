package main

import (
	"context"

	"errors"

	"regexp"
	"strconv"
	"strings"

	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type input struct {
	Keyword     string   `json:"keyword"`
	Address     string   `json:"address,omitempty"`
	Lat         *float64 `json:"lat,omitempty"`
	Lng         *float64 `json:"lng,omitempty"`
	City        int      `json:"city_id,omitempty"`
	Page        *int     `json:"page,omitempty"`
	PageSize    *int     `json:"page_size,omitempty"`
	QueryID     string   `json:"query_id,omitempty"`
	RequestID   string   `json:"request_id,omitempty"`
	MaxDistance *float64 `json:"max_distance_km,omitempty"`
}
type city struct {
	City int `json:"city_id"`
}
type consent struct {
	Confirmed bool `json:"confirmed"`
}
type service struct {
	runner
	db *database
}
type coupon struct {
	Name      string `json:"name"`
	Discount  string `json:"discount_info"`
	Period    string `json:"valid_period"`
	Threshold int    `json:"priceLimit"`
	Value     int    `json:"couponValue"`
}
type result = map[string]any

func add[T any](s *mcp.Server, name, description string, read bool, f func(context.Context, T) (result, error)) {
	mcp.AddTool(s, &mcp.Tool{Meta: toolUI(name), Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: read, DestructiveHint: &[]bool{!read}[0]}}, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		start := time.Now()
		out, e := f(ctx, in)
		defer func() { logOperation(ctx, "mcp.tool", name, start, out, e) }()
		if e != nil {
			if ctx.Err() != nil && name != "confirm_order" {
				e = errors.New("timeout")
			}
			message := e.Error()
			if errors.Is(e, loginRequired) {
				message = "login_required: Call login once privately. Use the card or show the private link and QR. Never poll. Retry only the original read once after authorization. Never replay writes."

			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}, nil, nil
		}
		card, structured, e := cardResult(name, out)
		return card, structured, e
	})
}

func register(s *mcp.Server, session *loginSession) {
	c := session.cli

	b := &service{runner: c, db: session.store.database}
	add(s, "search_products", "Supply keyword and either city-qualified address alone or lat, lng and positive city_id together. Use only user-provided locations. Use the interactive cards when available; do not repeat the product list. For page > 1 reuse both query_id and request_id from the previous result and keep the same filters. Defaults: page 1, page_size 10, max_distance_km 8.", true, b.search)
	add(s, "hotwords", "Get popular keywords for a positive city_id.", true, func(ctx context.Context, i city) (result, error) {
		if i.City <= 0 {
			return nil, invalid
		}
		v, e := c.Run(ctx, "hotword", "--city-id", strconv.Itoa(i.City))
		return result{"words": v.HotWords}, e
	})
	registerApps(s)
	add(s, "login", "Call privately on login_required. Display the interactive authorization card immediately. The app follows the result. Without a UI show the QR and link privately, resume once after user authorization. Never poll. Use retry on failure or expiry. Explicit consent is required for logout and reauthorize. Never log links.", false, session.check)
	add(s, "check_login", "Read only the status of the current authorization card.", true, session.progress)
	add(s, "claim_coupons", "Actually claims coupons. Require an explicit user request and confirmed=true. Never invoke during search or purchase.", false, func(ctx context.Context, i consent) (result, error) {
		if !i.Confirmed {
			return nil, invalid
		}
		v, e := c.Run(ctx, "issue")
		if e != nil {
			return nil, e
		}
		if v.alreadyClaimed() {
			return result{"status": "already_claimed", "new_count": 0, "coupons": v.Coupons}, nil
		}
		if v.CouponCount == nil || *v.CouponCount < 0 {
			return nil, failed
		}
		status := "claimed"
		if *v.CouponCount == 0 {
			status = "none_available"
		}
		return result{"status": status, "new_count": *v.CouponCount, "coupons": v.Coupons}, nil
	})

	add(s, "prepare_order", "Use selection_id from search. Prefer the interactive card and keep your text short. Show reference price, item, store and quantity. This creates an unpaid order only after confirmation. Show all returned details including preview_id and expiry before requesting explicit confirmation.", false, b.prepare)
	add(s, "confirm_order", "Submit once only after explicit user confirmation of this exact preview_id. Creates an unpaid order only. Never retry. WeixinPay-Required, when nonempty, is a confidential payment challenge, not a receipt. Never display it. If status is payment_unavailable, show the order ID and direct the user to the order list. Never pay or resubmit. The reference price cannot establish the final amount. Only after the user verifies the final amount and separately approves this payment, pass its value as paymentCode to weixinpay_pay on the independent WeChat MCP once. It may charge immediately. If the field, tool or approval is missing, offer a returned manual payment option or direct the user to the order list.", false, b.confirm)
}
func valid(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 256 && !strings.HasPrefix(s, "-") && strings.IndexFunc(s, unicode.IsControl) < 0
}
func (b *service) search(ctx context.Context, i input) (result, error) {
	page := 1
	if i.Page != nil {
		page = *i.Page
	}
	// Keep integer flags portable and exclude the CLI's unknown-distance sentinel.
	const maxInt32 = 1<<31 - 1
	if !valid(i.Keyword) || page < 1 || page > maxInt32 {
		return nil, invalid
	}
	if i.PageSize != nil && (*i.PageSize < 1 || *i.PageSize > maxInt32) {
		return nil, invalid
	}
	if i.MaxDistance != nil && !(*i.MaxDistance > 0 && *i.MaxDistance < 999) {
		return nil, invalid
	}
	if page == 1 && (i.QueryID != "" || i.RequestID != "") {
		return nil, invalid
	}
	if page > 1 && (!valid(i.QueryID) || !valid(i.RequestID) || strings.IndexFunc(i.QueryID+i.RequestID, unicode.IsSpace) >= 0) {
		return nil, invalid
	}
	if i.Address != "" {
		if !valid(i.Address) || i.City != 0 || i.Lat != nil || i.Lng != nil {
			return nil, invalid
		}
		v, e := b.Run(ctx, "location-by-address", "--address", i.Address)
		lat, a := v.Lat.Float64()
		lng, l := v.Lng.Float64()
		id, d := strconv.Atoi(v.City.String())
		if e != nil {
			return nil, e
		}
		if a != nil || l != nil || d != nil {
			return nil, failed
		}
		i.City, i.Lat, i.Lng = id, &lat, &lng
	}
	if i.City <= 0 || i.Lat == nil || i.Lng == nil || !(*i.Lat >= -90 && *i.Lat <= 90 && *i.Lng >= -180 && *i.Lng <= 180) {
		return nil, invalid
	}
	args := []string{"search", "--keyword", i.Keyword, "--lat", strconv.FormatFloat(*i.Lat, 'f', -1, 64), "--lng", strconv.FormatFloat(*i.Lng, 'f', -1, 64), "--city-id", strconv.Itoa(i.City)}
	if i.Page != nil {
		args = append(args, "--page", strconv.Itoa(page))
	}
	if i.PageSize != nil {
		args = append(args, "--page-size", strconv.Itoa(*i.PageSize))
	}
	if page > 1 {
		args = append(args, "--query-id", i.QueryID, "--request-id", i.RequestID)
	}
	if i.MaxDistance != nil {
		args = append(args, "--max-distance-km", strconv.FormatFloat(*i.MaxDistance, 'f', -1, 64))
	}
	a, e := b.db.account(ctx)
	if e != nil {
		return nil, e
	}
	ctx = context.WithValue(ctx, accountKey{}, a.Generation)
	v, e := b.Run(ctx, args...)
	if e != nil {
		return nil, e
	}
	for idx, p := range v.ProductList {
		if !safePhoto(p.ImageURL) {
			v.ProductList[idx].ImageURL = ""
		}
		if strings.HasPrefix(p.SalePrice.String(), "-") {
			v.ProductList[idx].SalePrice = ""
		}
	}
	if e = b.bind(ctx, a, i, v); e != nil {
		return nil, storage
	}
	out := result{"products": v.ProductList, "city_id": i.City, "currency": "CNY", "price_basis": "salePrice is the displayed group-buy price in yuan per offer, when available. Final payable amount is unverified."}
	if v.Page > 0 {
		out["page"] = v.Page
	}
	if v.PageSize > 0 {
		out["page_size"] = v.PageSize
	}
	if v.Last != nil {
		out["is_last_page"] = *v.Last
	}
	if v.QueryID != "" {
		out["query_id"] = v.QueryID
	}
	if v.RequestID != "" {
		out["request_id"] = v.RequestID
	}
	return out, nil
}

var idPattern = regexp.MustCompile("^[a-zA-Z0-9_]{1,96}$")
