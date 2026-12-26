package main

import "golang.org/x/sys/unix"

// EVFILT_PROC observes exit without consuming the child's wait status.
func observeExit(pid int) error {
	fd, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	unix.CloseOnExec(fd)
	change := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(fd, []unix.Kevent_t{change}, events[:], nil)
		if err == unix.ESRCH {
			return nil
		} // Already exited before registration.
		if err == unix.EINTR {
			continue
		}
		if err != nil || n != 1 || events[0].Flags&unix.EV_ERROR != 0 {
			return failed
		}
		return nil
	}
}
