package main

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

const externalWatchMask = unix.IN_CLOSE_WRITE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_CREATE | unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF

type externalWatcher struct {
	fd                int
	hints             chan struct{}
	done              chan struct{}
	cancel            context.CancelFunc
	previous, current map[int]struct{}
}

func startExternalWatcher(ctx context.Context) (*externalWatcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &externalWatcher{fd: fd, hints: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel,
		previous: make(map[int]struct{}), current: make(map[int]struct{})}
	go w.read(ctx)
	return w, nil
}

func (w *externalWatcher) close() {
	w.cancel()
	<-w.done
	_ = unix.Close(w.fd)
}

func (w *externalWatcher) watch(dir *os.File) {
	if w == nil {
		return
	}
	// Bind the hint to the already confined directory, not to a mutable source path.
	fdPath := "/proc/self/fd/" + strconv.FormatUint(uint64(dir.Fd()), 10)
	descriptor, err := unix.InotifyAddWatch(w.fd, fdPath, externalWatchMask|unix.IN_ONLYDIR)
	if err == nil {
		w.current[descriptor] = struct{}{}
	}
}

func (w *externalWatcher) finishSweep() {
	if w == nil {
		return
	}
	for descriptor := range w.previous {
		if _, stillPresent := w.current[descriptor]; !stillPresent {
			_, _ = unix.InotifyRmWatch(w.fd, uint32(descriptor))
		}
	}
	w.previous, w.current = w.current, w.previous
	clear(w.current)
}

func (w *externalWatcher) read(ctx context.Context) {
	defer close(w.done)
	poll := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}}
	var buffer [16 * 1024]byte
	for ctx.Err() == nil {
		ready, err := unix.Poll(poll, 250)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		if ready == 0 {
			continue
		}
		if poll[0].Revents&unix.POLLIN == 0 {
			return
		}
		n, err := unix.Read(w.fd, buffer[:])
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		if hasExternalHint(buffer[:n]) {
			select {
			case w.hints <- struct{}{}:
			default:
			}
		}
	}
}

func hasExternalHint(events []byte) bool {
	for len(events) >= unix.SizeofInotifyEvent {
		mask := binary.NativeEndian.Uint32(events[4:8])
		nameLength := binary.NativeEndian.Uint32(events[12:16])
		if mask&unix.IN_Q_OVERFLOW != 0 || mask&(externalWatchMask&^unix.IN_CREATE) != 0 ||
			mask&(unix.IN_CREATE|unix.IN_ISDIR) == unix.IN_CREATE|unix.IN_ISDIR {
			return true
		}
		if uint64(nameLength) > uint64(len(events)-unix.SizeofInotifyEvent) {
			return false
		}
		events = events[unix.SizeofInotifyEvent+int(nameLength):]
	}
	return false
}
