package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type purchase struct {
	Selection string `json:"selection_id"`
	Quantity  int    `json:"quantity"`
}
type confirmation struct {
	ID        string `json:"preview_id"`
	Confirmed *bool  `json:"confirmed,omitempty"`
}
type display struct {
	Product, Store, Price string
	Lat                   string `json:"Lat,omitempty"`
	Lng                   string `json:"Lng,omitempty"`
}

func newID() string { var b [24]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

var consumed = errors.New("invalid_or_consumed_preview")
var uncertain = errors.New("order_outcome_unknown: do not retry; verify in the order list")

// The precise center travels with the client, never in a new database
// row. Authenticate it against the selection so it cannot be swapped between
// orders. The one-shot preview reuses the same sealed suffix for idempotency.
type center struct{ Lat, Lng string }

func (b *service) selectionRef(id string, i input) string {
	data, _ := json.Marshal(center{
		strconv.FormatFloat(*i.Lat, 'f', -1, 64),
		strconv.FormatFloat(*i.Lng, 'f', -1, 64),
	})
	sealed := b.db.box.Seal(nil, nil, data, []byte("center:"+id))
	return id + "." + base64.RawURLEncoding.EncodeToString(sealed)
}

func (b *service) openCenter(id, encoded string, d *display) error {
	if encoded == "" && d.Lat != "" && d.Lng != "" {
		return nil // Older offers stored both fields in the encrypted item.
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(sealed) < b.db.box.Overhead() {
		return invalid
	}
	data, err := b.db.box.Open(nil, nil, sealed, []byte("center:"+id))
	var point center
	if err != nil || json.Unmarshal(data, &point) != nil || point.Lat == "" || point.Lng == "" {
		return invalid
	}
	d.Lat, d.Lng = point.Lat, point.Lng
	return nil
}

func (b *service) bind(ctx context.Context, a Account, i input, v reply) error {
	for idx := range v.ProductList {
		v.ProductList[idx].Selection = ""
	}
	if a.Phase != "authenticated" || !valid(v.RequestID) {
		return nil
	}
	return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for idx, p := range v.ProductList {
			if !valid(p.ProductID) || !valid(p.PoiID) || strings.TrimSpace(p.ProductName) == "" || strings.TrimSpace(p.PoiName) == "" {
				continue
			}
			item := Intent{ID: newID(), Generation: a.Generation, Request: v.RequestID, Product: p.ProductID, Store: p.PoiID, City: i.City, State: "selected"}
			data, _ := json.Marshal(display{Product: p.ProductName, Store: p.PoiName, Price: p.SalePrice.String()})
			item.Item = b.db.box.Seal(nil, nil, data, []byte(item.ID))
			if tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&item).Error != nil {
				return storage
			}
			var saved Intent
			if tx.Where(&Intent{Generation: a.Generation, Request: v.RequestID, Product: p.ProductID, Store: p.PoiID, City: i.City}).First(&saved).Error != nil {
				return storage
			}
			if saved.State == "selected" {
				v.ProductList[idx].Selection = b.selectionRef(saved.ID, i)
			}
		}
		return nil
	})
}
func (b *service) prepare(ctx context.Context, i purchase) (result, error) {
	selection, encoded, _ := strings.Cut(i.Selection, ".")
	if !idPattern.MatchString(selection) || i.Quantity < 1 {
		return nil, invalid
	}
	a, e := b.db.account(ctx)
	if e != nil {
		return nil, e
	}
	if a.Phase != "authenticated" {
		return nil, loginRequired
	}
	var item Intent
	err := b.db.WithContext(ctx).Where(&Intent{ID: selection, Generation: a.Generation}).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, consumed
	}
	if err != nil {
		return nil, storage
	}
	var d display
	data, e := b.db.box.Open(nil, nil, item.Item, []byte(item.ID))
	if e != nil || json.Unmarshal(data, &d) != nil {
		return nil, failed
	}
	if b.openCenter(item.ID, encoded, &d) != nil {
		return nil, invalid
	}
	if item.State == "selected" {
		preview := newID()
		tx := b.db.WithContext(ctx).Model(&Intent{}).Where(&Intent{ID: item.ID, State: "selected"}).Updates(Intent{Preview: preview, State: "pending", Quantity: i.Quantity})
		if tx.Error != nil {
			return nil, storage
		}
		if tx.RowsAffected == 0 {
			return nil, consumed
		}
		item.Preview, item.Quantity = preview, i.Quantity
	} else if item.State != "pending" || item.Quantity != i.Quantity {
		return nil, consumed
	}
	if encoded != "" {
		item.Preview += "." + encoded
	}
	out := result{"preview_id": item.Preview, "request_id": item.Request, "product_id": item.Product, "product_name": d.Product, "poi_id": item.Store, "poi_name": d.Store, "city_id": item.City, "quantity": item.Quantity, "notice": "Displayed price per offer only. Final total and terms must be verified on the payment page."}
	if d.Price != "" {
		out["reference_price_cny"] = d.Price
	}
	return out, nil
}
func (b *service) confirm(ctx context.Context, i confirmation) (result, error) {
	preview, encoded, _ := strings.Cut(i.ID, ".")
	if (i.Confirmed != nil && !*i.Confirmed) || !idPattern.MatchString(preview) {
		return nil, invalid
	}
	var item Intent
	var d display
	var corrupt bool
	// Commit the one-shot reservation before any external effect. A crash leaves
	// unknown durable, even if the upstream ignores correlation identifiers.
	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var a Account
		if tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&a, 1).Error != nil {
			return storage
		}
		if a.Phase != "authenticated" {
			return loginRequired
		}
		pending := Intent{Generation: a.Generation, Preview: preview, State: "pending"}
		if err := tx.Where(&pending).First(&item).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return consumed
			}
			return storage
		}
		data, e := b.db.box.Open(nil, nil, item.Item, []byte(item.ID))
		corrupt = e != nil || json.Unmarshal(data, &d) != nil
		if !corrupt {
			if e := b.openCenter(item.ID, encoded, &d); e != nil {
				return e
			}
		}
		changed := tx.Model(&Intent{}).Where(&pending).Update("state", "unknown")
		if changed.Error != nil {
			return storage
		}
		if changed.RowsAffected != 1 {
			return consumed
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, consumed) || errors.Is(err, loginRequired) || errors.Is(err, invalid) {
			return nil, err
		}
		return nil, storage
	}
	requestLog(ctx).Info("order.reserved")
	if corrupt {
		return nil, uncertain
	}
	ctx = context.WithValue(ctx, accountKey{}, item.Generation)
	v, e := b.Run(ctx, "create-unpaid", "--product-id", item.Product, "--poi-id", item.Store, "--city-id", strconv.Itoa(item.City), "--quantity", strconv.Itoa(item.Quantity), "--lat", d.Lat, "--lng", d.Lng)
	if errors.Is(e, unsupported) {
		return nil, unsupported
	}
	if e != nil || !valid(v.OrderID) {
		return nil, uncertain
	}
	out := checkoutResult(v)
	logCheckout(ctx, v, out)
	saved := b.db.WithContext(ctx).Model(&Intent{}).Where(&Intent{ID: item.ID, State: "unknown"}).Updates(Intent{State: "submitted", OrderID: v.OrderID})
	if saved.Error != nil || saved.RowsAffected != 1 {
		return nil, uncertain
	}
	return out, nil
}

const maxPaymentCode = 1 << 16

type paymentMethod struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// Never mirror a private provider challenge into a public link or image.
func containsChallenge(raw, code string) bool {
	if strings.TrimSpace(code) == "" {
		return false
	}
	decoded, _ := url.QueryUnescape(raw)
	return strings.Contains(raw, code) || strings.Contains(decoded, code)
}

func validChallenge(code string) bool {
	return len(code) <= maxPaymentCode && strings.TrimSpace(code) != "" && strings.IndexFunc(code, unicode.IsControl) < 0
}

func checkoutResult(v reply) result {
	methods := []paymentMethod{}
	out := result{"status": "unpaid", "order_id": v.OrderID, "notice": "Check amount and terms in the payment page. No payment was made. Do not retry."}
	if (v.AIPay == nil || *v.AIPay) && validChallenge(v.PaymentCode) {
		methods = append(methods, paymentMethod{"wechat_pay", "微信支付"})
		out["WeixinPay-Required"] = v.PaymentCode
		out["notice"] = "WeixinPay-Required is the private paymentCode for weixinpay_pay on the independent WeChat MCP. Do not display it. Final amount unverified. Never retry a charge."
	}
	if httpsLink(v.PayShortLink) && !containsChallenge(v.PayShortLink, v.PaymentCode) {
		methods = append(methods, paymentMethod{"payment_page", "付款页"})
		out["payment_url"] = v.PayShortLink
	}
	if safePhoto(v.PayQRCodeImage) && !containsChallenge(v.PayQRCodeImage, v.PaymentCode) {
		methods = append(methods, paymentMethod{"qr_code", "扫码付款"})
		out["payment_qr_image"] = v.PayQRCodeImage
	}
	out["payment_methods"] = methods
	if len(methods) == 0 {
		out["status"] = "payment_unavailable"
		out["notice"] = "Order submitted without a usable payment method. Check the order ID in Meituan. Never resubmit or initiate payment."
	}
	return out
}

// Keep request correlation local. The device ID identifies the session
// and carries no upstream idempotency guarantee.
func (c command) submit(ctx context.Context, args []string) (reply, error) {
	mode, e := c.Run(ctx, "check-wx-ai-pay")
	if e != nil || mode.AIPay == nil {
		return reply{}, unsupported
	}
	device, e := c.Run(ctx, "get-device-token")
	if e != nil || !valid(device.Device) {
		return reply{}, unsupported
	}
	v, e := c.Run(ctx, append(append([]string{"order"}, args...), "--uuid", device.Device)...)
	if e != nil {
		return reply{}, e
	}
	if v.AIPay == nil || *v.AIPay != *mode.AIPay || v.Success == nil || !*v.Success {
		return reply{}, uncertain
	}
	return v, nil
}
