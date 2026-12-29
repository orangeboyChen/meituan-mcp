package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:generate go run go.uber.org/mock/mockgen -source=main.go -destination=mock_test.go -package=main
type runner interface {
	Run(context.Context, ...string) (reply, error)
}
type command struct {
	path, state string
	args        []string
}
type reply struct {
	OK, Success    *bool
	Error          string
	Cached         bool
	Code           json.Number
	City           json.Number `json:"cityId"`
	Lat            json.Number
	Lng            json.Number
	ProductList    []product
	Last           *bool  `json:"isLastPage"`
	QueryID        string `json:"queryId"`
	RequestID      string `json:"requestId"`
	Page           int    `json:"page"`
	PageSize       int    `json:"pageSize"`
	HotWords       []string
	Logged         *bool
	Type, URL      string
	CouponCount    *int `json:"coupon_count"`
	Coupons        []coupon
	Cleared        bool   `json:"cli_cache_cleared"`
	Device         string `json:"device_token"`
	AIPay          *bool  `json:"useWxAIPay"`
	PaymentCode    string `json:"WeixinPay-Required"`
	PayShortLink   string `json:"payShortLink"`
	PayQRCodeImage string `json:"payQrCodeImage"`
	OrderID        string
}
type product struct {
	Selection    string      `json:"selection_id,omitempty"`
	ProductID    string      `json:"productId"`
	PoiID        string      `json:"poiId"`
	ProductName  string      `json:"productName"`
	PoiName      string      `json:"poiName"`
	DistanceText string      `json:"distanceText,omitempty"`
	ImageURL     string      `json:"imageUrl,omitempty"`
	SalePrice    json.Number `json:"salePrice,omitempty"`
}

func (v reply) alreadyClaimed() bool {
	return v.Cached || v.Code.String() == "1014"
}

func (v reply) accepted(name string) bool {
	if name == "issue" && v.alreadyClaimed() {
		return true
	}
	if v.OK != nil && !*v.OK || v.Success != nil && !*v.Success {
		return false
	}
	switch name {
	case "issue":
		return (v.Success != nil || v.OK != nil) && v.CouponCount != nil && *v.CouponCount >= 0
	case "search":
		return v.ProductList != nil
	case "hotword":
		return v.HotWords != nil
	case "check-login":
		return v.Logged != nil
	case "location-by-address":
		return v.City != "" && v.Lat != "" && v.Lng != ""
	default:
		return v.OK != nil
	}
}

var authorizationPending = errors.New("authorization_pending")
var loginRequired = errors.New("login_required")
var unsupported = errors.New("unpaid_order_unavailable")
var failed = errors.New("cli_failure")
var invalid = errors.New("invalid_arguments")

// One gateway owns one state directory. All commands share this queue because
// even a search can invalidate a cached session. Waiting uses the tool budget.
type stateRunner struct {
	runner
	gate chan struct{}
}

func (s *stateRunner) Run(ctx context.Context, args ...string) (reply, error) {
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return reply{}, failed
	}
	return s.runner.Run(ctx, args...)
}

func (c command) Run(ctx context.Context, args ...string) (output reply, problem error) {
	if len(args) == 0 {
		return reply{}, failed
	}
	start := time.Now()
	operation := commandName(args[0])
	defer func() { logOperation(ctx, "cli.call", operation, start, nil, problem) }()
	if ctx.Err() != nil {
		return reply{}, failed
	}
	cmd := exec.Command(c.path, append(c.args[:len(c.args):len(c.args)], args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{"HOME=" + c.state, "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		requestLog(ctx).Warn("cli.start_failed", "operation", operation)
		return reply{}, failed
	}
	pid := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- observeExit(pid) }()
	const limit = 1 << 20
	var data []byte
	read := make(chan error, 1)
	go func() {
		var err error
		data, err = io.ReadAll(io.LimitReader(out, limit+1))
		if len(data) > limit {
			err = failed
		}
		read <- err
	}()

	// A descendant can retain stdout after the leader exits, or the leader
	// can close stdout early. Wait for both signals under the same deadline.
	for problem == nil && (read != nil || exited != nil) {
		select {
		case problem = <-read:
			read = nil
		case problem = <-exited:
			exited = nil
		case <-ctx.Done():
			problem = ctx.Err()
		}
	}
	// The unreaped leader pins the private group ID. Never signal it after Wait.
	// Close our pipe too, so even a detached writer cannot delay cancellation.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = out.Close()
	if read != nil {
		<-read
	}
	if exited != nil {
		<-exited
	}
	var v reply
	exitErr := cmd.Wait()
	if problem != nil || ctx.Err() != nil {
		return reply{}, failed
	}
	if json.Unmarshal(data, &v) != nil {
		requestLog(ctx).Warn("cli.invalid_json", "operation", operation)
		return reply{}, failed
	}
	if args[0] == "order" && (v.Error == "UNKNOWN_COMMAND" || v.Error == "UNSUPPORTED") {
		return reply{}, unsupported
	}
	if args[0] == "auth-poll-token" && v.Error == "POLL_FAILED" {
		return reply{}, authorizationPending
	}
	if v.Error == "NO_TOKEN" || v.Error == "RE_LOGIN" || v.Code.String() == "401" {
		return reply{}, loginRequired
	}
	if exitErr != nil {
		requestLog(ctx).Warn("cli.exit_failed", "operation", operation)
		return reply{}, failed
	}
	if !v.accepted(args[0]) {
		requestLog(ctx).Warn("cli.rejected", "operation", operation)
		return reply{}, failed
	}
	return v, nil
}

type privateResponse struct {
	http.ResponseWriter
	status int
}

func (w *privateResponse) WriteHeader(code int) {
	w.status = code
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(code)
}
func (w privateResponse) Write(p []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	return w.ResponseWriter.Write(p)
}
func (w privateResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func handler(cli *vault, key string) http.Handler {
	login := &loginSession{store: cli, cli: &stateRunner{runner: cli, gate: make(chan struct{}, 1)}, gate: make(chan struct{}, 1)}
	s := mcp.NewServer(&mcp.Implementation{Name: "meituan-mcp", Version: "1.0.0"}, &mcp.ServerOptions{Logger: slog.New(slog.DiscardHandler)})
	register(s, login)
	server := func(*http.Request) *mcp.Server { return s }
	h := mcp.NewStreamableHTTPHandler(server, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: slog.New(slog.DiscardHandler)})
	expected := sha256.Sum256([]byte("Bearer " + key))
	return accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/mcp" || r.Header.Get("Origin") != "" {
			w.WriteHeader(403)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
}
func listenAddr() string {
	if addr := os.Getenv("LISTEN_ADDR"); addr != "" {
		return addr
	}
	return ":8080"
}

func run() error {
	key, p, d := os.Getenv("API_KEY"), os.Getenv("CLI_COMMAND"), os.Getenv("CLI_STATE")
	var a []string
	if len(key) < 32 || !filepath.IsAbs(p) || !filepath.IsAbs(d) || os.MkdirAll(d, 0700) != nil {
		return invalid
	}
	if raw := os.Getenv("CLI_ARGS"); raw != "" && json.Unmarshal([]byte(raw), &a) != nil {
		return invalid
	}
	store, e := newVault(command{p, d, a})
	if e != nil {
		return e
	}
	pool, _ := store.DB.DB()
	defer pool.Close()
	listener, err := net.Listen("tcp", listenAddr())
	if err != nil {
		return listenFailed
	}
	slog.Info("gateway.ready")
	return (&http.Server{Handler: handler(store, key), ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second}).Serve(listener)
}
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("startup.failed", "code", errorCode(err))
		os.Exit(1)
	}
}
