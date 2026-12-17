// File board_watch.go implements the flicker-free ANSI live-refreshing
// terminal dashboard loop (`flowsk board --watch` / `flowsk status --watch`)
// with alternate-screen cursor lifecycle management, terminal resize handling,
// Lip Gloss status bar rendering, and live agent lease countdown updates.
package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

const (
	ansiAltScreenEnter = "\x1b[?1049h\x1b[?25l"
	ansiAltScreenExit  = "\x1b[?25h\x1b[?1049l"
	ansiClearAndHome   = "\x1b[2J\x1b[H"

	minWatchInterval     = 250 * time.Millisecond
	defaultWatchInterval = 2 * time.Second
	defaultTermWidth     = 120
	defaultTermHeight    = 40
)

type boardWatchOptions struct {
	interval   time.Duration
	now        func() time.Time
	resizeCh   <-chan os.Signal
	sizeFn     func(io.Writer) (int, int)
	tickCh     <-chan time.Time
	sigIntCh   <-chan os.Signal
	afterFrame func(frame int)
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func detectTerminalSizeFromEnv() (width, height int) {
	width = defaultTermWidth
	height = defaultTermHeight
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			width = v
		}
	}
	if raw := strings.TrimSpace(os.Getenv("LINES")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			height = v
		}
	}
	return width, height
}

func (h *boardHandler) runBoardWatch(
	ctx context.Context,
	w io.Writer,
	cfg boardFetchConfig,
	watchOpts boardWatchOptions,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if w == nil {
		w = io.Discard
	}

	interval := watchOpts.interval
	if interval == 0 {
		interval = defaultWatchInterval
	}
	if interval < minWatchInterval {
		return fmt.Errorf("--interval must be >= %s when --watch is enabled, got %s", minWatchInterval, interval)
	}

	nowFn := watchOpts.now
	if nowFn == nil {
		nowFn = time.Now
	}
	sizeFn := watchOpts.sizeFn
	if sizeFn == nil {
		sizeFn = detectTerminalSize
	}

	lastPayload, err := h.fetchBoardPayload(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	if isTerminalWriter(w) {
		if _, writeErr := io.WriteString(w, ansiAltScreenEnter); writeErr != nil {
			return writeErr
		}
		defer func() {
			_, _ = io.WriteString(w, ansiAltScreenExit)
		}()
	}

	sigIntCh := watchOpts.sigIntCh
	if sigIntCh == nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt)
		defer signal.Stop(ch)
		sigIntCh = ch
	}

	resizeCh := watchOpts.resizeCh
	if resizeCh == nil {
		ch := make(chan os.Signal, 4)
		stopResize := subscribeResizeSignals(ch)
		defer stopResize()
		resizeCh = ch
	}

	tickCh := watchOpts.tickCh
	if tickCh == nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	frameIdx := 0
	emitFrame := func(fetchErr error) error {
		width, height := sizeFn(w)
		if renderErr := renderWatchFrame(w, h.formatter, h.opts, lastPayload, fetchErr, nowFn(), interval, width, height); renderErr != nil {
			return renderErr
		}
		frameIdx++
		if watchOpts.afterFrame != nil {
			watchOpts.afterFrame(frameIdx)
		}
		return nil
	}

	if err := emitFrame(nil); err != nil {
		return err
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-sigIntCh:
			if !ok {
				sigIntCh = nil
				continue
			}
			return nil
		case _, ok := <-resizeCh:
			if !ok {
				resizeCh = nil
				continue
			}
		drainResize:
			for {
				select {
				case _, more := <-resizeCh:
					if !more {
						resizeCh = nil
						break drainResize
					}
				default:
					break drainResize
				}
			}
			if ctx.Err() != nil {
				return nil
			}
			if err := emitFrame(nil); err != nil {
				return err
			}
		case _, ok := <-tickCh:
			if !ok {
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			nextPayload, refreshErr := h.fetchBoardPayload(ctx, cfg)
			if refreshErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				if err := emitFrame(refreshErr); err != nil {
					return err
				}
				continue
			}
			lastPayload = nextPayload
			if err := emitFrame(nil); err != nil {
				return err
			}
		}
	}
}

func renderWatchFrame(
	w io.Writer,
	formatter OutputFormatter,
	opts *GlobalOptions,
	payload any,
	fetchErr error,
	now time.Time,
	interval time.Duration,
	width, height int,
) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if width <= 0 {
		width = defaultTermWidth
	}
	if height <= 0 {
		height = defaultTermHeight
	}

	format := FormatAuto
	maxTokens := 0
	if opts != nil {
		format = opts.Format
		maxTokens = opts.MaxTokens
	}
	resolved := ResolveOutputFormat(w, format)

	var frame bytes.Buffer
	frame.WriteString(ansiClearAndHome)

	badge := tuiTitleBadgeStyle.Render("FLOWSK WATCH")
	meta := tuiSubtitleStyle.Render(fmt.Sprintf(
		"%s  |  every %s  |  %dx%d  |  Ctrl-C to exit",
		now.Format("15:04:05"),
		interval,
		width,
		height,
	))
	frame.WriteString(lipgloss.JoinHorizontal(lipgloss.Center, badge, "  ", meta))
	frame.WriteByte('\n')

	divWidth := min(max(width, 20), 100)
	frame.WriteString(tuiMutedStyle.Render(strings.Repeat("─", divWidth)))
	frame.WriteString("\n\n")

	if fetchErr != nil {
		frame.WriteString(tuiWarnStyle.Render(fmt.Sprintf("⚠ Refresh error: %v", fetchErr)))
		frame.WriteString("\n\n")
	}

	if payload != nil {
		var err error
		if formatter != nil {
			err = formatter.Format(&frame, resolved, maxTokens, payload)
		} else {
			err = renderAt(&frame, resolved, maxTokens, payload, now)
		}
		if err != nil {
			return err
		}
	}

	_, err := w.Write(frame.Bytes())
	return err
}
