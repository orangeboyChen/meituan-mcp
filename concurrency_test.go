package main

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"go.uber.org/mock/gomock"
)

func TestConcurrentPrefix(t *testing.T) {
	prefix := make([]string, 3, 16)
	copy(prefix, []string{"-c", `[ "$0" = fixed ] && [ "$1" = hotword ] && [ "$2" = --city-id ] || exit 1
 printf '{"ok":true,"hotWords":["%s"]}' "$3"`, "fixed"})
	c := command{"/bin/sh", t.TempDir(), prefix}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, 24)
	for i := range cap(done) {
		go func() {
			<-start
			id := strconv.Itoa(i + 1)
			v, err := c.Run(ctx, "hotword", "--city-id", id)
			if err == nil && (len(v.HotWords) != 1 || v.HotWords[0] != id) {
				err = errors.New("crossed command arguments")
			}
			done <- err
		}()
	}
	close(start)
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func TestStateQueue(t *testing.T) {
	cli := NewMockrunner(gomock.NewController(t))
	s := &stateRunner{runner: cli, gate: make(chan struct{}, 1)}
	entered := make(chan struct{})
	release := make(chan struct{})
	cli.EXPECT().Run(gomock.Any(), "auth-get-code").DoAndReturn(func(context.Context, ...string) (reply, error) {
		close(entered)
		<-release
		return reply{}, nil
	})
	done := make(chan struct{})
	go func() { defer close(done); s.Run(context.Background(), "auth-get-code") }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := s.Run(ctx, "issue")
	close(release)
	<-done
	if !errors.Is(err, failed) || ctx.Err() != context.DeadlineExceeded {
		t.Fatal("state writer did not respect queue deadline")
	}
	cli.EXPECT().Run(gomock.Any(), "issue").Return(reply{}, nil)
	if _, err := s.Run(context.Background(), "issue"); err != nil {
		t.Fatal("state gate was not released")
	}
}
