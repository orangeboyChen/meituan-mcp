package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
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
	requestLog(ctx).Log(ctx, level, event, "operation", operation, "code", code, "duration_ms", time.Since(start).Milliseconds())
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
