package downloader

import (
	"io"
	"sync"
	"sync/atomic"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

// The markers of a terminal's "synchronized output" (private mode 2026):
// between them it takes in what is written and paints nothing. A terminal
// that does not know the mode ignores both.
const (
	holdPaint    = "\x1b[?2026h"
	releasePaint = "\x1b[?2026l"
)

// frameSync keeps the mpb bars from flashing. mpb repaints by erasing every
// bar and writing them all again, each refresh; a terminal that paints
// between the two shows the bars gone for an instant (seen by the user
// under WSL, 2026-12-06, and gone with the markers). So each frame is put
// between the markers, and the terminal shows it whole.
//
// mpb has no hook around a frame, and handing it a writer of our own that
// adds the markers costs what it knows about the terminal: it then draws 80
// columns wide and no longer trims the bars to the height of the screen.
// Instead the bars say when a frame starts: mpb asks every bar for its row
// before it writes anything, so a decorator on each bar (mark) is called
// ahead of the frame, and the first one called holds the painting. The
// release is a write to the Progress: mpb takes those in the same loop that
// renders, so it comes back only once the frame is on the terminal.
//
// Nothing here runs unless mpb renders, which it only does on a terminal.
type frameSync struct {
	out  io.Writer   // the terminal: os.Stdout, where mpb draws
	held atomic.Bool // a frame is being written
	wg   sync.WaitGroup
}

// mark is the decorator that goes on every bar. It takes no room in the row.
func (f *frameSync) mark(p *mpb.Progress) decor.Decorator {
	return decor.Any(func(decor.Statistics) string {
		f.hold(p)
		return ""
	})
}

// hold stops the terminal painting until the frame mpb is building has been
// written. Every bar of the frame calls it; the first call is the one that
// counts.
func (f *frameSync) hold(p *mpb.Progress) {
	if !f.held.CompareAndSwap(false, true) {
		return
	}
	io.WriteString(f.out, holdPaint) //nolint:errcheck // a terminal that is gone has nothing to paint
	f.wg.Go(func() {
		// Empty, so nothing is printed: it is the wait for mpb's loop to
		// be done with the frame. After the bars are over it returns at once.
		p.Write(nil)                        //nolint:errcheck
		io.WriteString(f.out, releasePaint) //nolint:errcheck
		f.held.Store(false)
	})
}

// wait returns once no frame is held, so a run does not end with the
// terminal still told to paint nothing. Call it after p.Wait.
func (f *frameSync) wait() { f.wg.Wait() }
