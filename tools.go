package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skip2/go-qrcode"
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
type purchase struct {
	Product  string `json:"product_id"`
	Store    string `json:"poi_id"`
	City     int    `json:"city_id"`
	Quantity int    `json:"quantity"`
}
type confirmation struct {
	ID        string `json:"preview_id"`
	Confirmed bool   `json:"confirmed"`
}
type pending struct {
	args    []string
	expires time.Time
}
type service struct {
	runner
	mu       sync.Mutex
	previews map[string]pending
}
type result = map[string]any

func add[T any](s *gateway, name, description string, read bool, f func(context.Context, T) (result, error)) {
	mcp.AddTool(s.Server, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: read, DestructiveHint: &[]bool{!read}[0]}}, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, e := f(ctx, in)
		if e != nil {
			if ctx.Err() != nil {
				e = errors.New("timeout")
			}
			slog.Warn("tool failed", "tool", name, "code", e.Error())
			message := e.Error()
			if errors.Is(e, loginRequired) {
				message = "login_required: Call check_login with {} now in a private channel without asking for login status. If already authenticated, retry the read once. Otherwise show both the QR image and link privately. After the user authorizes, call check_login once. Retry only the original read once. Never replay writes or reuse consent."
				if !s.login {
					message = "login_required: This client lacks login access. Use the authorized write client for this account."
				}
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}, nil, nil
		}
		if link, ok := out["authorization_url"].(string); ok {
			png, err := qrcode.Encode(link, qrcode.Medium, -6)
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "authorization_link_invalid"}}}, nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "Scan the QR code or open this private authorization link: " + link},
				&mcp.ImageContent{MIMEType: "image/png", Data: png},
			}}, out, nil
		}
		return nil, out, nil
	})
}

type gateway struct {
	*mcp.Server
	login bool
}

// One CLI account is shared by both keys. Serialize authorization across
// requests without retaining any credentials in the HTTP server.
type loginSession struct {
	cli     runner
	gate    chan struct{}
	link    string
	expires time.Time
}

func (l *loginSession) check(ctx context.Context, _ struct{}) (result, error) {
	select {
	case l.gate <- struct{}{}:
		defer func() { <-l.gate }()
	case <-ctx.Done():
		return nil, failed
	}
	if l.link != "" && time.Now().Before(l.expires) {
		_, err := l.cli.Run(ctx, "auth-poll-token")
		if (errors.Is(err, authorizationPending) || errors.Is(err, loginRequired)) && time.Now().Before(l.expires) {
			return result{"completed": false, "status": "authorization_required", "authorization_url": l.link}, nil
		}
		if err == nil {
			l.link = ""
			return result{"completed": true, "status": "logged_in"}, nil
		}
		if !errors.Is(err, loginRequired) && !errors.Is(err, authorizationPending) {
			return nil, failed
		}
	}
	l.link = ""
	v, err := l.cli.Run(ctx, "auth-get-code")
	if err != nil {
		return nil, failed
	}
	if v.Type == "token" {
		return result{"completed": true, "status": "logged_in"}, nil
	}
	u, err := url.Parse(v.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || v.Type != "auth_link" {
		return nil, failed
	}
	l.link = v.URL
	l.expires = time.Now().Add(2 * time.Minute)
	return result{"completed": false, "status": "authorization_required", "authorization_url": l.link}, nil
}

func register(server *mcp.Server, session *loginSession, write, orders, login bool) {
	c := session.cli
	s := &gateway{server, login}
	b := &service{runner: c, previews: map[string]pending{}}
	add(s, "search_products", "Supply keyword and either city-qualified address alone or lat, lng and positive city_id together. Use only user-provided locations. For page > 1 reuse both query_id and request_id from the previous result and keep the same filters. Defaults: page 1, page_size 10, max_distance_km 8.", true, b.search)
	add(s, "hotwords", "Get popular keywords for a positive city_id.", true, func(ctx context.Context, i city) (result, error) {
		if i.City <= 0 {
			return nil, invalid
		}
		v, e := c.Run(ctx, "hotword", "--city-id", strconv.Itoa(i.City))
		return result{"words": v.HotWords}, e
	})
	if !s.login {
		return
	}
	add(s, "check_login", "On login_required call once privately. Show both QR and HTTPS link if authorization is required. After the user authorizes, call this same tool once. Never loop, log or forward the link.", false, session.check)
	if !write {
		return
	}
	add(s, "claim_coupons", "Actually claims coupons. Require an explicit user request and confirmed=true. Never invoke during search or purchase.", false, func(ctx context.Context, i consent) (result, error) {
		if !i.Confirmed {
			return nil, invalid
		}
		v, e := c.Run(ctx, "issue")
		if e != nil {
			return nil, e
		}
		if v.alreadyClaimed() {
			return result{"status": "already_claimed", "new_count": 0}, nil
		}
		if v.CouponCount == nil || *v.CouponCount < 0 {
			return nil, failed
		}
		status := "claimed"
		if *v.CouponCount == 0 {
			status = "none_available"
		}
		return result{"status": status, "new_count": *v.CouponCount}, nil
	})
	if orders {
		add(s, "prepare_order", "Fetch a binding quote. Show all returned details including preview_id and expiry before requesting explicit confirmation.", true, b.prepare)
		add(s, "confirm_order", "Submit once only after explicit user confirmation of this exact preview_id. Never pay or retry.", false, b.confirm)
	}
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
	v, e := b.Run(ctx, args...)
	if e != nil {
		return nil, e
	}
	for idx, p := range v.ProductList {
		if strings.HasPrefix(p.SalePrice.String(), "-") {
			v.ProductList[idx].SalePrice = ""
		}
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
var amount = regexp.MustCompile("^(0|[1-9][0-9]{0,9})[.][0-9]{2}$")

func (b *service) prepare(ctx context.Context, i purchase) (result, error) {
	if !idPattern.MatchString(i.Product) || !idPattern.MatchString(i.Store) || i.City <= 0 || i.Quantity < 1 || i.Quantity > 99 {
		return nil, invalid
	}
	args := []string{"--product-id", i.Product, "--poi-id", i.Store, "--city-id", strconv.Itoa(i.City), "--quantity", strconv.Itoa(i.Quantity)}
	v, e := b.Run(ctx, append([]string{"quote"}, args...)...)
	q := v.Quote
	if e != nil {
		return nil, e
	}
	if q == nil || q.ProductID != i.Product || q.PoiID != i.Store || !valid(q.ProductName) || !valid(q.PoiName) || !valid(q.Validity) || !amount.MatchString(q.Total) || q.Currency != "CNY" || !idPattern.MatchString(q.Reference) {
		return nil, failed
	}
	id := hex.EncodeToString(secureID())
	now := time.Now()
	expires := now.Add(90 * time.Second)
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, p := range b.previews {
		if !now.Before(p.expires) {
			delete(b.previews, k)
		}
	}
	if len(b.previews) >= 256 {
		return nil, errors.New("busy")
	}
	b.previews[id] = pending{append(args, "--reference", q.Reference, "--total", q.Total, "--idempotency-key", id), expires}
	q.Reference = ""
	return result{"preview_id": id, "expires": expires.UTC(), "quote": q, "selection": i}, nil
}
func secureID() []byte { var buf [24]byte; rand.Read(buf[:]); return buf[:] }
func (b *service) confirm(ctx context.Context, i confirmation) (result, error) {
	if !i.Confirmed {
		return nil, invalid
	}
	b.mu.Lock()
	p, ok := b.previews[i.ID]
	delete(b.previews, i.ID)
	b.mu.Unlock()
	if !ok || !time.Now().Before(p.expires) {
		return nil, errors.New("invalid_or_consumed_preview")
	}
	v, e := b.Run(ctx, append([]string{"order"}, p.args...)...)
	if errors.Is(e, loginRequired) {
		return nil, loginRequired
	}
	if e != nil || !idPattern.MatchString(v.OrderID) {
		return nil, errors.New("order_outcome_unknown")
	}
	return result{"order_id": v.OrderID}, nil
}
