package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	OK, Success *bool
	Error       string
	Cached      bool
	Code        json.Number
	City        json.Number `json:"cityId"`
	Lat         json.Number
	Lng         json.Number
	ProductList []product
	Last        *bool  `json:"isLastPage"`
	QueryID     string `json:"queryId"`
	RequestID   string `json:"requestId"`
	Page        int    `json:"page"`
	PageSize    int    `json:"pageSize"`
	HotWords    []string
	Logged      *bool
	Type, URL   string
	CouponCount *int `json:"coupon_count"`
	Quote       *quote
	OrderID     string
}
type product struct {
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

type quote struct{ ProductID, PoiID, ProductName, PoiName, Total, Currency, Validity, Reference string }

var authorizationPending = errors.New("authorization_pending")
var loginRequired = errors.New("login_required")
var failed = errors.New("cli_failure")
var invalid = errors.New("invalid_arguments")

// One gateway owns one state directory. Both keys share this queue because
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

func (c command) Run(ctx context.Context, args ...string) (reply, error) {
	if len(args) == 0 || ctx.Err() != nil {
		return reply{}, failed
	}
	cmd := exec.Command(c.path, append(c.args[:len(c.args):len(c.args)], args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{"HOME=" + c.state, "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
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
	var problem error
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
	if problem != nil || ctx.Err() != nil || json.Unmarshal(data, &v) != nil {
		return reply{}, failed
	}
	if args[0] == "auth-poll-token" && v.Error == "POLL_FAILED" {
		return reply{}, authorizationPending
	}
	if v.Error == "NO_TOKEN" || v.Error == "RE_LOGIN" || v.Code.String() == "401" {
		return reply{}, loginRequired
	}
	if exitErr != nil || !v.accepted(args[0]) {
		return reply{}, failed
	}
	return v, nil
}

type privateResponse struct{ http.ResponseWriter }

func (w privateResponse) WriteHeader(code int) {
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(code)
}
func (w privateResponse) Write(p []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	return w.ResponseWriter.Write(p)
}
func (w privateResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func handler(cli runner, key, write string, orders bool) http.Handler {
	mux := http.NewServeMux()
	login := &loginSession{cli: &stateRunner{runner: cli, gate: make(chan struct{}, 1)}, gate: make(chan struct{}, 1)}
	for _, k := range []string{key, write} {
		if k == "" {
			continue
		}
		s := mcp.NewServer(&mcp.Implementation{Name: "meituan-mcp", Version: "1.0.0"}, nil)
		register(s, login, k == write, orders, k == write)
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
		expected := sha256.Sum256([]byte("Bearer " + k))
		mux.Handle("/"+map[bool]string{true: "write", false: "read"}[k == write], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				w.WriteHeader(401)
				return
			}
			h.ServeHTTP(privateResponse{w}, r)
		}))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		r.URL.Path = "/read"
		if write != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+write)) == 1 {
			r.URL.Path = "/write"
		}
		mux.ServeHTTP(w, r)
	})
}
func run() error {
	key, w, p, d := os.Getenv("API_KEY"), os.Getenv("WRITE_API_KEY"), os.Getenv("CLI_COMMAND"), os.Getenv("CLI_STATE")
	var a []string
	if len(key) < 32 || w == key || w != "" && len(w) < 32 || !filepath.IsAbs(p) || !filepath.IsAbs(d) || os.MkdirAll(d, 0700) != nil {
		return invalid
	}
	if raw := os.Getenv("CLI_ARGS"); raw != "" && json.Unmarshal([]byte(raw), &a) != nil {
		return invalid
	}
	return (&http.Server{Addr: ":8080", Handler: handler(command{p, d, a}, key, w, os.Getenv("ENABLE_ORDERS") == "true"), ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe()
}
func main() {
	if run() != nil {
		slog.Error("startup", "code", "configuration_or_listener")
		os.Exit(1)
	}
}
