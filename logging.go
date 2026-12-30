package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

var listenFailed = errors.New("listener_unavailable")

type requestLogKey struct{}

// Background authorization needs the trace, not the request or its headers.
func detachedLog(ctx context.Context) context.Context {
	return context.WithValue(context.Background(), requestLogKey{}, requestLog(ctx))
}

func requestLog(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(requestLogKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

// Never interpolate an error, command argument or arbitrary result into logs.
func errorCode(err error) string {
	switch {
	case errors.Is(err, locationNeeded):
		return "location_required"
	case errors.Is(err, uncertain):
		return "order_outcome_unknown"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, logoutUnverified):
		return "logout_unverified"
	}
	for _, known := range []error{listenFailed, storage, credentials, invalid, consumed, unsupported, failed, loginRequired, authorizationPending} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "internal_error"
}

func outcome(out result) string {
	phase, _ := out["status"].(string)
	switch phase {
	case "awaiting", "authenticated", "expired", "failed", "signed_out",
		"already_claimed", "claimed", "none_available", "unpaid", "payment_unavailable":
		return phase
	}
	return "ok"
}

func logOperation(ctx context.Context, event, operation string, start time.Time, out result, err error) {
	code, level := outcome(out), slog.LevelInfo
	if err != nil {
		code = errorCode(err)
		if ctx.Err() != nil && !errors.Is(err, uncertain) {
			code = errorCode(ctx.Err())
		}
		level = slog.LevelWarn
	} else if code == "failed" || code == "payment_unavailable" {
		level = slog.LevelWarn
	}
	logger := requestLog(ctx)
	logger.Log(ctx, level, event, "operation", operation, "code", code, "duration_ms", time.Since(start).Milliseconds())
}

func commandName(name string) string {
	switch name {
	case "get-device-token", "auth-get-code", "auth-poll-token", "get-token", "check-login", "logout",
		"hotword", "search", "location-by-address", "issue", "check-wx-ai-pay", "order":
		return name
	}
	return "unknown"
}

func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := newID()
		logger := slog.With("trace_id", id)
		w.Header().Set("X-Request-ID", id)
		endpoint := "other"
		switch r.URL.Path {
		case "/mcp", "/healthz":
			endpoint = r.URL.Path
		}
		response := &privateResponse{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			level := slog.LevelInfo
			if r.Context().Err() != nil {
				level = slog.LevelWarn
				logger.Warn("http.canceled")
			}
			if response.status >= 400 {
				level = slog.LevelWarn
			}
			logger.Log(r.Context(), level, "http.request", "endpoint", endpoint, "status", response.status, "duration_ms", time.Since(start).Milliseconds())
		}()
		next.ServeHTTP(response, r.WithContext(context.WithValue(r.Context(), requestLogKey{}, logger)))
	})
}

// Classify the adapter result separately from order submission. Never attach
// raw order fields, payment URLs or credentials to the request logger.
func logCheckout(ctx context.Context, v reply, out result) {
	mode := "unknown"
	if v.AIPay != nil {
		mode = "manual"
		if *v.AIPay {
			mode = "wechat"
		}
	}
	wechat := out["WeixinPay-Required"] != nil
	page := out["payment_url"] != nil
	qr := out["payment_qr_image"] != nil
	reason := "manual_only"
	switch {
	case wechat:
		reason = "challenge_available"
	case v.PaymentCode != "" && strings.TrimSpace(v.PaymentCode) == "":
		reason = "blank_challenge"
	case len(v.PaymentCode) > maxPaymentCode:
		reason = "oversize_challenge"
	case v.PaymentCode != "" && !validChallenge(v.PaymentCode):
		reason = "invalid_challenge"
	case v.PaymentCode != "":
		reason = "mode_mismatch"
	case mode == "wechat":
		reason = "missing_challenge"
	case !page && !qr:
		reason = "no_usable_route"
	}
	route := "unavailable"
	switch {
	case wechat && (page || qr):
		route = "mixed"
	case wechat:
		route = "wechat_pay"
	case page || qr:
		route = "manual"
	}
	pageReason, qrReason := "missing", "missing"
	if page {
		pageReason = "usable"
	} else if v.PayShortLink != "" {
		pageReason = "rejected"
	}
	if qr {
		qrReason = "usable"
	} else if v.PayQRCodeImage != "" {
		qrReason = "rejected"
	}
	requestLog(ctx).Info("checkout.routes", "page_reason", pageReason, "qr_reason", qrReason, "route", route,
		"mode", mode, "reason", reason,
		"challenge_present", v.PaymentCode != "", "has_wechat", wechat,
		"page_present", v.PayShortLink != "", "has_page", page,
		"qr_present", v.PayQRCodeImage != "", "has_qr", qr)
}
