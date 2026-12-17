//go:build windows

// File board_watch_windows.go provides Windows resize signal stubs and
// environment-variable terminal dimension fallback for `flowsk board --watch`.
package cli

import (
	"io"
	"os"
)

func subscribeResizeSignals(_ chan<- os.Signal) func() {
	return func() {}
}

func detectTerminalSize(_ io.Writer) (width, height int) {
	return detectTerminalSizeFromEnv()
}
