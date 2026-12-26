package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCommandBounds(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
	}{
		{"inherited", "sleep 3 & wait", 150 * time.Millisecond},
		{"orphan", "sleep 3 & exit 0", 150 * time.Millisecond},
		{"closed", "exec 1>&-; sleep 3 & wait", 150 * time.Millisecond},
		{"excess", "sleep 3 & head -c 1048577 /dev/zero; wait", 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			c := command{"/bin/sh", t.TempDir(), []string{"-c", tc.script}}
			start := time.Now()
			_, err := c.Run(ctx, "search")
			if !errors.Is(err, failed) || time.Since(start) > 1500*time.Millisecond {
				t.Errorf("expected bounded redacted failure after %v", time.Since(start))
			}
		})
	}
}

func TestCommandLimit(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "synthetic")
	body := `{"ok":true}`
	if err := os.WriteFile(file, []byte(body+strings.Repeat(" ", (1<<20)-len(body))), 0600); err != nil {
		t.Fatal(err)
	}
	c := command{"/bin/cat", dir, nil}
	if _, err := c.Run(context.Background(), file); err != nil {
		t.Fatal("rejected response at limit")
	}
}

func TestCancelStopsHelper(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The helper would create a marker if the gateway only closed its reader.
	c := command{"/bin/sh", dir, []string{"-c", `(touch "$HOME/ready"; sleep 1; touch "$HOME/survived") & wait`}}
	done := make(chan error, 1)
	go func() { _, err := c.Run(ctx, "search"); done <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("synthetic helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != failed {
			t.Fatal("expected redacted cancellation")
		}
	case <-time.After(800 * time.Millisecond):
		t.Fatal("slow cancellation")
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "survived")); !os.IsNotExist(err) {
		t.Fatal("helper survived cancellation")
	}
}
