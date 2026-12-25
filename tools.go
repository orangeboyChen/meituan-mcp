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
)

type input struct {
	Keyword string   `json:"keyword"`
	Address string   `json:"address,omitempty"`
	Lat     *float64 `json:"lat,omitempty"`
	Lng     *float64 `json:"lng,omitempty"`
	City    int      `json:"city_id,omitempty"`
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

func add[T any](s *mcp.Server, name, description string, read bool, f func(context.Context, T) (result, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: read, DestructiveHint: &[]bool{!read}[0]}}, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, e := f(ctx, in)
		if e != nil {
			if ctx.Err() != nil {
				e = errors.New("timeout")
			}
			slog.Warn("tool failed", "tool", name, "code", e.Error())
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: e.Error()}}}, nil, nil
		}
		return nil, out, nil
	})
}
func register(s *mcp.Server, c runner, write, orders bool) {
	b := &service{runner: c, previews: map[string]pending{}}
	add(s, "search_products", "Supply keyword and either city-qualified address alone or lat, lng and positive city_id together. Use only user-provided locations.", true, b.search)
	add(s, "hotwords", "Get popular keywords for a positive city_id.", true, func(ctx context.Context, i city) (result, error) {
		if i.City <= 0 {
			return nil, invalid
		}
		v, e := c.Run(ctx, "hotword", "--city-id", strconv.Itoa(i.City))
		return result{"words": v.HotWords}, e
	})
	add(s, "get_login_status", "Check mini-program login status only.", true, func(ctx context.Context, _ struct{}) (result, error) {
		v, e := c.Run(ctx, "check-login")
		if e != nil || v.Logged == nil {
			return nil, failed
		}
		return result{"logged": *v.Logged}, nil
	})
	if !write {
		return
	}
	add(s, "start_login", "Only on explicit request. Return the link only in a private user channel. Never log or forward it.", false, func(ctx context.Context, i consent) (result, error) {
		if !i.Confirmed {
			return nil, invalid
		}
		v, e := c.Run(ctx, "auth-get-code")
		u, err := url.Parse(v.URL)
		if e != nil || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || v.Type != "auth_link" {
			return nil, failed
		}
		return result{"authorization_url": v.URL}, nil
	})
	add(s, "poll_login", "After the user completes authorization, poll once.", false, func(ctx context.Context, _ struct{}) (result, error) {
		_, e := c.Run(ctx, "auth-poll-token")
		return result{"completed": e == nil}, e
	})
	add(s, "claim_coupons", "Actually claims coupons. Require an explicit user request and confirmed=true. Never invoke during search or purchase.", false, func(ctx context.Context, i consent) (result, error) {
		if !i.Confirmed {
			return nil, invalid
		}
		v, e := c.Run(ctx, "issue")
		if e != nil {
			return nil, failed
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
	if !valid(i.Keyword) {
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
		if e != nil || a != nil || l != nil || d != nil {
			return nil, failed
		}
		i.City, i.Lat, i.Lng = id, &lat, &lng
	}
	if i.City <= 0 || i.Lat == nil || i.Lng == nil || !(*i.Lat >= -90 && *i.Lat <= 90 && *i.Lng >= -180 && *i.Lng <= 180) {
		return nil, invalid
	}
	v, e := b.Run(ctx, "search", "--keyword", i.Keyword, "--lat", strconv.FormatFloat(*i.Lat, 'f', -1, 64), "--lng", strconv.FormatFloat(*i.Lng, 'f', -1, 64), "--city-id", strconv.Itoa(i.City))
	for idx, p := range v.ProductList {
		if strings.HasPrefix(p.SalePrice.String(), "-") {
			v.ProductList[idx].SalePrice = ""
		}
	}
	return result{"products": v.ProductList, "city_id": i.City, "currency": "CNY", "price_basis": "salePrice is the displayed group-buy price in yuan per offer, when available. Final payable amount is unverified."}, e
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
	if e != nil || q == nil || q.ProductID != i.Product || q.PoiID != i.Store || !valid(q.ProductName) || !valid(q.PoiName) || !valid(q.Validity) || !amount.MatchString(q.Total) || q.Currency != "CNY" || !idPattern.MatchString(q.Reference) {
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
	if e != nil || !idPattern.MatchString(v.OrderID) {
		return nil, errors.New("order_outcome_unknown")
	}
	return result{"order_id": v.OrderID}, nil
}
