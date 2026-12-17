//go:build !windows

// File board_watch_unix.go implements Unix/macOS/Linux SIGWINCH resize signal
// subscription and ioctl terminal dimension detection for `flowsk board --watch`.
package cli

import (
	"io"
	"math"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func subscribeResizeSignals(ch chan<- os.Signal) func() {
	if ch == nil {
		return func() {}
	}
	signal.Notify(ch, syscall.SIGWINCH)
	return func() {
		signal.Stop(ch)
	}
}

func detectTerminalSize(w io.Writer) (width, height int) {
	if f, ok := w.(*os.File); ok && f != nil {
		if fd := f.Fd(); fd <= uintptr(math.MaxInt) {
			if ws, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ); err == nil && ws != nil && ws.Col > 0 && ws.Row > 0 {
				return int(ws.Col), int(ws.Row)
			}
		}
	}
	return detectTerminalSizeFromEnv()
}
