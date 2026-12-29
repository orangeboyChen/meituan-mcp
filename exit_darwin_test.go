package main

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestExitResult(t *testing.T) {
	for _, tc := range []struct {
		name      string
		n         int
		event     unix.Kevent_t
		err, want error
	}{
		{"exit", 1, unix.Kevent_t{Fflags: unix.NOTE_EXIT}, nil, nil},
		{"already exited", 0, unix.Kevent_t{}, unix.ESRCH, nil},
		{"registration race", 1, unix.Kevent_t{Flags: unix.EV_ADD | unix.EV_ONESHOT | unix.EV_ERROR, Data: int64(unix.ESRCH)}, nil, nil},
		{"registration denied", 1, unix.Kevent_t{Flags: unix.EV_ERROR, Data: int64(unix.EPERM)}, nil, failed},
		{"syscall failure", 0, unix.Kevent_t{}, unix.EBADF, failed},
		{"missing event", 0, unix.Kevent_t{Flags: unix.EV_ERROR, Data: int64(unix.ESRCH)}, nil, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitResult(tc.n, tc.event, tc.err); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
