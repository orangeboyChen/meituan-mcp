package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type purchase struct {
	Selection string `json:"selection_id"`
	Quantity  int    `json:"quantity"`
}
type confirmation struct {
	ID        string `json:"preview_id"`
	Confirmed bool   `json:"confirmed"`
}
type display struct {
	Product, Store, Price, Lat, Lng string
}

func newID() string { var b [24]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func secureLink(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

var consumed = errors.New("invalid_or_consumed_preview")
var uncertain = errors.New("order_outcome_unknown: do not retry; verify in the order list")

func (b *service) bind(ctx context.Context, a Account, i input, v reply) error {
	for idx := range v.ProductList {
		v.ProductList[idx].Selection = ""
	}
	if a.Phase != "authenticated" || !valid(v.RequestID) {
		return nil
	}
	return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for idx, p := range v.ProductList {
			if !idPattern.MatchString(p.ProductID) || !idPattern.MatchString(p.PoiID) || !valid(p.ProductName) || !valid(p.PoiName) {
				continue
			}
			item := Intent{ID: newID(), Generation: a.Generation, Request: v.RequestID, Product: p.ProductID, Store: p.PoiID, City: i.City, State: "selected", Expires: time.Now().Add(10 * time.Minute)}
			data, _ := json.Marshal(display{p.ProductName, p.PoiName, p.SalePrice.String(), strconv.FormatFloat(*i.Lat, 'f', -1, 64), strconv.FormatFloat(*i.Lng, 'f', -1, 64)})
			item.Item = b.db.box.Seal(nil, nil, data, []byte(item.ID))
			if tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&item).Error != nil {
				return storage
			}
			var saved Intent
			if tx.Where(&Intent{Generation: a.Generation, Request: v.RequestID, Product: p.ProductID, Store: p.PoiID, City: i.City}).First(&saved).Error != nil {
				return storage
			}
			if saved.State == "selected" && time.Now().Before(saved.Expires) {
				v.ProductList[idx].Selection = saved.ID
			}
		}
		return nil
	})
}
func (b *service) prepare(ctx context.Context, i purchase) (result, error) {
	if !idPattern.MatchString(i.Selection) || i.Quantity < 1 || i.Quantity > 99 {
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
	err := b.db.WithContext(ctx).Where(&Intent{ID: i.Selection, Generation: a.Generation}).First(&item).Error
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
	if item.State == "selected" {
		preview := newID()
		expires := time.Now().Add(90 * time.Second)
		tx := b.db.WithContext(ctx).Model(&Intent{}).Where(&Intent{ID: item.ID, State: "selected"}).Where(clause.Gt{Column: "expires", Value: time.Now()}).Updates(Intent{Preview: preview, State: "pending", Quantity: i.Quantity, Expires: expires})
		if tx.Error != nil {
			return nil, storage
		}
		if tx.RowsAffected == 0 {
			return nil, consumed
		}
		item.Preview, item.Quantity, item.Expires = preview, i.Quantity, expires
	} else if item.State != "pending" || item.Quantity != i.Quantity || !time.Now().Before(item.Expires) {
		return nil, consumed
	}
	out := result{"preview_id": item.Preview, "request_id": item.Request, "expires": item.Expires.UTC(), "product_id": item.Product, "product_name": d.Product, "poi_id": item.Store, "poi_name": d.Store, "city_id": item.City, "quantity": item.Quantity, "notice": "Displayed price per offer only. Final total and terms must be verified on the payment page. Confirm only to create an unpaid order."}
	if d.Price != "" {
		out["reference_price_cny"] = d.Price
	}
	return out, nil
}
func (b *service) confirm(ctx context.Context, i confirmation) (result, error) {
	if !i.Confirmed || !idPattern.MatchString(i.ID) {
		return nil, invalid
	}
	var item Intent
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
		changed := tx.Model(&Intent{}).Where(&Intent{Generation: a.Generation, Preview: i.ID, State: "pending"}).Where(clause.Gt{Column: "expires", Value: time.Now()}).Update("state", "unknown")
		if changed.Error != nil {
			return storage
		}
		if changed.RowsAffected != 1 {
			return consumed
		}
		return tx.Where(&Intent{Preview: i.ID}).First(&item).Error
	})
	if err != nil {
		if errors.Is(err, consumed) || errors.Is(err, loginRequired) {
			return nil, err
		}
		return nil, storage
	}
	requestLog(ctx).Info("order.reserved")
	var d display
	data, e := b.db.box.Open(nil, nil, item.Item, []byte(item.ID))
	if e != nil || json.Unmarshal(data, &d) != nil {
		return nil, uncertain
	}
	ctx, cancel := context.WithDeadline(ctx, item.Expires)
	defer cancel()
	ctx = context.WithValue(ctx, accountKey{}, item.Generation)
	v, e := b.Run(ctx, "create-unpaid", "--product-id", item.Product, "--poi-id", item.Store, "--city-id", strconv.Itoa(item.City), "--quantity", strconv.Itoa(item.Quantity), "--lat", d.Lat, "--lng", d.Lng)
	if errors.Is(e, unsupported) {
		return nil, unsupported
	}
	if e != nil || !idPattern.MatchString(v.OrderID) {
		return nil, uncertain
	}
	saved := b.db.WithContext(ctx).Model(&Intent{}).Where(&Intent{ID: item.ID, State: "unknown"}).Updates(Intent{State: "submitted", OrderID: v.OrderID})
	if saved.Error != nil || saved.RowsAffected != 1 {
		return nil, uncertain
	}
	return checkoutResult(v), nil
}

func checkoutResult(v reply) result {
	out := result{"status": "unpaid", "order_id": v.OrderID, "notice": "Check amount and terms in the payment page. No payment was made. Do not retry."}
	if strings.TrimSpace(v.PaymentCode) != "" && len(v.PaymentCode) <= 65536 {
		out["WeixinPay-Required"] = v.PaymentCode
		out["notice"] = "WeixinPay-Required is a private payment challenge, not a receipt. Never display it. The final total is unavailable here. Never use the reference price. Only after independently verifying the final amount and obtaining separate explicit payment approval, pass its exact value as paymentCode to the independent WeChat MCP tool weixinpay_pay once. If the amount cannot be verified, do not call the payment tool. Check the order in Meituan. Never retry a charge."
	}
	if businessLink(v.PayShortLink) {
		out["payment_url"] = v.PayShortLink
	}
	if safePhoto(v.PayQRCodeImage) {
		out["payment_qr_image"] = v.PayQRCodeImage
	}
	if out["WeixinPay-Required"] == nil && out["payment_url"] == nil && out["payment_qr_image"] == nil {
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
