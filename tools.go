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
	Keyword        string   `json:"keyword"`
	LocationSource string   `json:"location_source,omitempty" jsonschema:"Search center provenance. current_location requires fresh user-authorized host coordinates. coordinates means an explicit pin. address means a specific user-supplied place. area is only for a user-requested city or district search. Never turn a district into a current location."`
	Address        string   `json:"address,omitempty" jsonschema:"For a named destination supply a city-qualified street address or specific landmark. A city or district alone is only for an explicitly requested area search. Omit for coordinates."`
	Lat            *float64 `json:"lat,omitempty" jsonschema:"Latitude from an authorized current fix or explicit pin. Pair with lng and city_id. Never estimate."`
	Lng            *float64 `json:"lng,omitempty" jsonschema:"Longitude from the same authorized fix or pin. Never estimate."`
	City           int      `json:"city_id,omitempty" jsonschema:"Positive city ID matching the supplied coordinates. Never guess a location from the city ID."`
	Page           *int     `json:"page,omitempty"`
	PageSize       *int     `json:"page_size,omitempty"`
	QueryID        string   `json:"query_id,omitempty"`
	RequestID      string   `json:"request_id,omitempty"`
	MaxDistance    *float64 `json:"max_distance_km,omitempty"`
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
			if errors.Is(e, locationNeeded) {
				message = "invalid_arguments: " + message
			}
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
	add(s, "search_products", "For nearby or near me (附近), prefer fresh user-authorized host lat, lng and city_id with location_source=current_location. If unavailable, ask the user to share a pin or a specific city-qualified address or landmark before searching. Never guess a city or district center, infer from IP or use an old location. For an explicit destination use address alone or a supplied pin. For explicit city or district searches use address with location_source=area and explain distances are relative to that area. Do not repeat exact locations in replies. For page > 1 reuse both query_id and request_id from the previous result and keep the same filters. Defaults: page 1, page_size 10, max_distance_km 8.", true, b.search)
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

	add(s, "prepare_order", "Preview an unpaid order from a search selection_id and quantity. Use the returned preview_id internally for confirm_order when the user requests an order.", false, b.prepare)
	add(s, "confirm_order", "Submit the preview_id once when the user requests this order. No extra confirmation is needed. Creates an unpaid order only. Never retry. Report only the returned payment_methods. Never infer WeChat Pay from unpaid status, a link or a QR. WeixinPay-Required is a private payment challenge. For an authorized payment with a verified total, use it once as paymentCode on the independent WeChat MCP weixinpay_pay tool. Never display it or retry a charge. For payment_unavailable, show the order ID and check the order list.", false, b.confirm)
}
func valid(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.HasPrefix(s, "-") && strings.IndexFunc(s, unicode.IsControl) < 0
}

var locationNeeded = errors.New("location_required: Ask the user to share their current location or a city-qualified street address or landmark. Do not guess an administrative center.")

// Inputs without provenance retain their original meaning. Coordinates alone
// cannot establish that the host supplied a current position.
func searchCenter(i input) (source, reason string, err error) {
	source = i.LocationSource
	if source == "" {
		switch {
		case i.Address != "":
			source = "address"
		case i.Lat != nil || i.Lng != nil:
			source = "coordinates"
		default:
			return "missing", "ask_location", locationNeeded
		}
	}
	switch source {
	case "current_location", "coordinates":
		if i.Address != "" {
			return source, "conflicting_inputs", locationNeeded
		}
		if i.Lat == nil || i.Lng == nil || i.City <= 0 {
			return source, "incomplete_fix", locationNeeded
		}
		if !(*i.Lat >= -90 && *i.Lat <= 90 && *i.Lng >= -180 && *i.Lng <= 180) {
			return source, "invalid_coordinates", invalid
		}
		return source, "direct", nil
	case "address", "area":
		if i.City != 0 || i.Lat != nil || i.Lng != nil {
			return source, "conflicting_inputs", invalid
		}
		if !valid(i.Address) {
			return source, "missing_place", locationNeeded
		}
		return source, "geocode", nil
	default:
		return "unknown", "invalid_source", invalid
	}
}

func (b *service) search(ctx context.Context, i input) (result, error) {
	page := 1
	if i.Page != nil {
		page = *i.Page
	}
	if !valid(i.Keyword) || page < 1 {
		return nil, invalid
	}
	if i.PageSize != nil && *i.PageSize < 1 {
		return nil, invalid
	}
	if i.MaxDistance != nil && *i.MaxDistance <= 0 {
		return nil, invalid
	}
	if page == 1 && (i.QueryID != "" || i.RequestID != "") {
		return nil, invalid
	}
	if page > 1 && (!valid(i.QueryID) || !valid(i.RequestID) || strings.IndexFunc(i.QueryID+i.RequestID, unicode.IsSpace) >= 0) {
		return nil, invalid
	}
	source, reason, err := searchCenter(i)
	log := requestLog(ctx).With("source", source)
	if err != nil {
		log.Warn("search.center", "reason", reason)
		return nil, err
	}
	if reason == "geocode" {
		v, e := b.Run(ctx, "location-by-address", "--address", i.Address)
		lat, a := v.Lat.Float64()
		lng, l := v.Lng.Float64()
		id, d := strconv.Atoi(v.City.String())
		if e != nil {
			log.Warn("search.center", "reason", "geocode_failed")
			return nil, e
		}
		if a != nil || l != nil || d != nil || id <= 0 || !(lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180) {
			log.Warn("search.center", "reason", "invalid_center")
			return nil, failed
		}
		i.City, i.Lat, i.Lng = id, &lat, &lng
	}
	log.Info("search.center", "reason", reason)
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
	out := result{"location_source": source, "products": v.ProductList, "city_id": i.City, "currency": "CNY", "price_basis": "salePrice is the displayed group-buy price in yuan per offer, when available. Final payable amount is unverified."}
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
