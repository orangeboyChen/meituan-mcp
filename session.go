package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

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

var logoutUnverified = errors.New("local_session_revoked_logout_unverified")

func status(phase string) result {
	return result{"status": phase, "completed": phase == "authenticated"}
}

func (l *loginSession) check(ctx context.Context, i loginInput) (result, error) {
	select {
	case l.gate <- struct{}{}:
		defer func() { <-l.gate }()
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
		requestLog(ctx).Info("login.revoked", "action", i.Action)
		if len(a.Sealed) > 0 {
			c, err := l.store.home(a)
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(c.state)
			v, err := c.Run(ctx, "logout")
			if err != nil || !v.Cleared {
				return nil, logoutUnverified
			}
			if _, err = c.Run(ctx, "get-token"); !errors.Is(err, loginRequired) {
				return nil, logoutUnverified
			}
		}
		if i.Action == "logout" {
			return result{"status": "signed_out", "local_revoked": true}, nil
		}
		a = empty
	case "", "check":
		// A new login call can recover a failed attempt after an upgrade.
		// Explicit status reads must never start a new authorization.
		if i.Action == "" && a.Phase == "failed" {
			return l.start(ctx, a)
		}
		if a.Phase == "failed" || a.Phase == "expired" {
			return status(a.Phase), nil
		}
		if a.Phase == "authenticated" {
			bound := context.WithValue(ctx, accountKey{}, a.Generation)
			// The mini-program logged flag is independent of account validity.
			for _, probe := range []string{"get-token", "check-login"} {
				_, err := l.cli.Run(bound, probe)
				if errors.Is(err, loginRequired) {
					if err := l.store.expireAuthenticated(ctx, a.Generation); err != nil {
						return nil, err
					}
					return status("expired"), nil
				}
				if err != nil {
					return nil, err
				}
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
		if a.Phase == "awaiting" && !time.Now().Before(a.Deadline) {
			if l.cancel != nil {
				l.cancel()
			}
		} else if a.Phase != "failed" && a.Phase != "expired" {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	return l.start(ctx, a)
}

func (l *loginSession) awaiting(a Account) result {
	return result{"attempt_id": attemptID(a.Generation), "status": "awaiting", "authorization_url": l.link, "expires": a.Deadline.UTC(), "completed": false}
}

// Bound both type and outcome before logging. The adapter controls every
// response value, including error strings and unexpected type names.
func challengeOutcome(ctx context.Context, v reply, err error) string {
	kind := v.Type
	switch kind {
	case "auth_link", "token":
	case "":
		kind = "missing"
	default:
		kind = "unknown"
	}
	logger := requestLog(ctx).With("type", kind, "has_link", v.URL != "")
	code := "awaiting"
	switch {
	case err != nil:
		code = "command_failed"
	case kind == "token":
		code = "cached"
	case kind != "auth_link":
		code = "unexpected_type"
	case v.URL == "":
		code = "missing_link"
	default:
		if reason := linkRejection(v.URL); reason != "" {
			code = "invalid_link"
			logger = logger.With("reason", reason)
		}
	}
	if code == "cached" || code == "awaiting" {
		logger.Info("login.challenge", "code", code)
	} else {
		logger.Warn("login.challenge", "code", code)
	}
	return code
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
		return l.finish(ctx, a, "failed", nil), nil
	}
	v, e := c.Run(ctx, "auth-get-code")
	switch challengeOutcome(ctx, v, e) {
	case "cached":
		bounded, cancel := context.WithDeadline(ctx, a.Deadline)
		defer cancel()
		return l.verify(bounded, c, a), nil
	case "awaiting":
		// Transfer the temporary state to the background worker below.
	default:
		return l.finish(ctx, a, "failed", nil), nil
	}
	l.link, l.generation = v.URL, a.Generation
	poll, cancel := context.WithDeadline(detachedLog(ctx), a.Deadline)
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
			l.finish(poll, a, "expired", nil)
			return
		}
		if err != nil {
			l.finish(poll, a, "failed", nil)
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
				return l.finish(ctx, a, "expired", nil)
			}
			return l.finish(ctx, a, "failed", nil)
		}
	}
	sealed, err := l.store.capture(ctx, c, a.Generation)
	if err != nil {
		return l.finish(ctx, a, "failed", nil)
	}
	if ctx.Err() != nil {
		return l.finish(ctx, a, "expired", nil)
	}
	return l.finish(ctx, a, "authenticated", sealed)
}
func (l *loginSession) finish(ctx context.Context, a Account, phase string, sealed []byte) result {
	start := time.Now()
	ctx, cancel := context.WithTimeout(detachedLog(ctx), 5*time.Second)
	defer cancel()
	next := Account{Generation: newID(), Phase: phase, Sealed: sealed}
	if phase == "authenticated" {
		next.Generation = a.Generation
	}
	if err := l.store.replace(ctx, a.Generation, next); err != nil {
		logOperation(ctx, "login.finish", "persist", start, nil, err)
		return status("failed")
	}
	logOperation(ctx, "login.finish", "persist", start, status(phase), nil)
	return status(phase)
}

// The component can read only this attempt's phase. It cannot start a
// session, refresh credentials or recover an old authorization link.
type statusInput struct {
	Attempt string `json:"attempt_id"`
}

func attemptID(generation string) string {
	sum := sha256.Sum256([]byte("authorization:" + generation))
	return hex.EncodeToString(sum[:])
}

func (l *loginSession) progress(ctx context.Context, i statusInput) (result, error) {
	if !idPattern.MatchString(i.Attempt) {
		return nil, invalid
	}
	a, e := l.store.account(ctx)
	if e != nil {
		return nil, e
	}
	if attemptID(a.Generation) != i.Attempt {
		if a.Phase == "expired" || a.Phase == "failed" || a.Phase == "signed_out" {
			return status(a.Phase), nil
		}
		return status("expired"), nil
	}
	if a.Phase == "awaiting" && !time.Now().Before(a.Deadline) {
		return status("expired"), nil
	}
	return status(a.Phase), nil
}
