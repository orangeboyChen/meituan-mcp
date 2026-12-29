package main

import (
	"context"
	"encoding/base64"
	"errors"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skip2/go-qrcode"
	"os"
	"time"
)

type loginInput struct {
	Action    string `json:"action,omitempty" jsonschema:"Default login. Use reauthorize or logout only on explicit user request with confirmed=true."`
	Confirmed bool   `json:"confirmed,omitempty"`
}
type loginSession struct {
	cli        runner
	store      *vault
	gate       chan struct{}
	link       string
	generation string
	cancel     context.CancelFunc
	done       chan struct{}
}

func status(phase string) result {
	return result{"status": phase, "completed": phase == "authenticated"}
}

type authorizationWait struct {
	done       <-chan struct{}
	generation string
}

func (l *loginSession) check(ctx context.Context, i loginInput) (result, error) {
	return l.begin(ctx, i, nil)
}
func (l *loginSession) begin(ctx context.Context, i loginInput, wait *authorizationWait) (result, error) {
	select {
	case l.gate <- struct{}{}:
		defer func() {
			if wait != nil {
				wait.done = l.done
				wait.generation = l.generation
			}
			<-l.gate
		}()
	case <-ctx.Done():
		return nil, failed
	}
	a, e := l.store.account(ctx)
	if e != nil {
		return nil, e
	}
	if a.Phase != "awaiting" {
		l.link = ""
	}
	switch i.Action {
	case "logout", "reauthorize":
		if !i.Confirmed {
			return nil, invalid
		}
		if l.cancel != nil {
			l.cancel()
			select {
			case <-l.done:
			case <-ctx.Done():
				return nil, failed
			}
			l.cancel = nil
			a, e = l.store.account(ctx)
			if e != nil {
				return nil, e
			}
		}
		l.link = ""
		empty := Account{Generation: newID(), Phase: "signed_out"}
		// Revoke local access durably even if the adapter subsequently fails.
		if e = l.store.replace(ctx, a.Generation, empty); e != nil {
			return nil, e
		}
		if len(a.Sealed) > 0 {
			c, err := l.store.home(a)
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(c.state)
			v, err := c.Run(ctx, "logout")
			if err != nil || !v.Cleared {
				return nil, errors.New("local_session_revoked_logout_unverified")
			}
			if _, err = c.Run(ctx, "get-token"); !errors.Is(err, loginRequired) {
				return nil, errors.New("local_session_revoked_logout_unverified")
			}
		}
		if i.Action == "logout" {
			return result{"status": "signed_out", "local_revoked": true}, nil
		}
		a = empty
	case "", "check":
		if a.Phase == "failed" || a.Phase == "expired" {
			return status(a.Phase), nil
		}
		if a.Phase == "authenticated" {
			if _, err := l.cli.Run(context.WithValue(ctx, accountKey{}, a.Generation), "get-token"); err != nil {
				if errors.Is(err, loginRequired) {
					return status("expired"), nil
				}
				return nil, err
			}
			// A successful online response proves the request was accepted. The
			// mini-program's logged flag is separate from the account session.
			if _, err := l.cli.Run(context.WithValue(ctx, accountKey{}, a.Generation), "check-login"); err != nil {
				if errors.Is(err, loginRequired) {
					return status("expired"), nil
				}
				return nil, err
			}
			return status("authenticated"), nil
		}
		if a.Phase == "awaiting" {
			if !time.Now().Before(a.Deadline) {
				if l.cancel != nil {
					l.cancel()
				}
				if e = l.store.replace(ctx, a.Generation, Account{Generation: newID(), Phase: "expired"}); e != nil {
					return nil, e
				}
				return status("expired"), nil
			}
			if l.generation != a.Generation || l.link == "" {
				// Only one active gateway per database. On process restart the
				// previous authorization channel cannot be recovered safely.
				if e = l.store.replace(ctx, a.Generation, Account{Generation: newID(), Phase: "expired"}); e != nil {
					return nil, e
				}
				return status("expired"), nil
			}
			return l.awaiting(a), nil
		}
	case "retry":
		if a.Phase != "failed" && a.Phase != "expired" {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	return l.start(ctx, a)
}

func (l *loginSession) awaiting(a Account) result {
	return result{"status": "awaiting", "authorization_url": l.link, "expires": a.Deadline.UTC(), "completed": false}
}
func (l *loginSession) start(ctx context.Context, old Account) (result, error) {
	c, e := l.store.home(Account{})
	if e != nil {
		return nil, e
	}
	defer func() {
		if c.state != "" {
			os.RemoveAll(c.state)
		}
	}()
	a := Account{Phase: "awaiting", Generation: newID(), Deadline: time.Now().Add(10 * time.Minute)}
	if e = l.store.replace(ctx, old.Generation, a); e != nil {
		return nil, e
	}
	if _, err := c.Run(ctx, "get-device-token"); err != nil {
		return l.finish(a, "failed", nil), nil
	}
	v, e := c.Run(ctx, "auth-get-code")
	if e == nil && v.Type == "token" {
		bounded, cancel := context.WithDeadline(ctx, a.Deadline)
		defer cancel()
		return l.verify(bounded, c, a), nil
	}
	if e != nil || v.Type != "auth_link" || !secureLink(v.URL) {
		return l.finish(a, "failed", nil), nil
	}
	l.link, l.generation = v.URL, a.Generation
	poll, cancel := context.WithDeadline(context.Background(), a.Deadline)
	l.cancel = cancel
	done := make(chan struct{})
	l.done = done
	child := c
	c.state = ""
	go func() {
		defer close(done)
		defer cancel()
		defer os.RemoveAll(child.state)
		_, err := child.Run(poll, "auth-poll-token")
		if poll.Err() != nil {
			l.finish(a, "expired", nil)
			return
		}
		if err != nil {
			l.finish(a, "failed", nil)
			return
		}
		l.verify(poll, child, a)
	}()
	return l.awaiting(a), nil
}
func (l *loginSession) verify(ctx context.Context, c command, a Account) result {
	for _, op := range []string{"get-token", "check-login"} {
		if _, e := c.Run(ctx, op); e != nil {
			if errors.Is(e, loginRequired) || ctx.Err() != nil {
				return l.finish(a, "expired", nil)
			}
			return l.finish(a, "failed", nil)
		}
	}
	sealed, err := l.store.capture(c, a.Generation)
	if err != nil {
		return l.finish(a, "failed", nil)
	}
	if ctx.Err() != nil {
		return l.finish(a, "expired", nil)
	}
	return l.finish(a, "authenticated", sealed)
}
func (l *loginSession) finish(a Account, phase string, sealed []byte) result {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	next := Account{Generation: newID(), Phase: phase, Sealed: sealed}
	if phase == "authenticated" {
		next.Generation = a.Generation
	}
	if l.store.replace(ctx, a.Generation, next) != nil {
		return status("failed")
	}
	return status(phase)
}

// Wait outside the gate so another request can resume or revoke this attempt.
func (l *loginSession) login(ctx context.Context, req *mcp.CallToolRequest, i loginInput) (*mcp.CallToolResult, any, error) {
	setup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var wait authorizationWait
	out, e := l.begin(setup, i, &wait)
	if e != nil {
		return nil, nil, e
	}
	link, ok := out["authorization_url"].(string)
	if !ok {
		return nil, out, nil
	}
	meta := mcp.Meta{"authorization_url": link, "expires": out["expires"]}
	content := []mcp.Content{&mcp.TextContent{Text: "Scan or open privately: " + link}}
	if png, err := qrcode.Encode(link, qrcode.Medium, -6); err == nil {
		meta["qr_png_base64"] = base64.StdEncoding.EncodeToString(png)
		content = append(content, &mcp.ImageContent{MIMEType: "image/png", Data: png})
	}
	token := req.Params.GetProgressToken()
	// MCP forbids unsolicited progress without a client-provided token.
	if token == nil {
		return &mcp.CallToolResult{Content: content}, out, nil
	}
	notify := func(n float64, msg string, fields mcp.Meta) error {
		return req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: n, Message: msg, Meta: fields})
	}
	if notify(1, "Scan the QR code or open this private link: "+link, meta) != nil {
		return nil, nil, failed
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for n := 2.0; ; n++ {
		select {
		case <-ctx.Done():
			return nil, nil, failed
		case <-wait.done:
			a, err := l.store.account(ctx)
			if err != nil {
				return nil, nil, err
			}
			if a.Generation != wait.generation && a.Phase != "expired" && a.Phase != "failed" {
				return nil, status("expired"), nil
			}
			if a.Phase == "awaiting" {
				return nil, status("failed"), nil
			}
			return nil, status(a.Phase), nil
		case <-heartbeat.C:
			if notify(n, "Waiting for authorization", nil) != nil {
				return nil, nil, failed
			}
		}
	}
}
