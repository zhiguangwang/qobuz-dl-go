package downloader

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// pacer spaces a run out (Options.Delay): one track at a time, and a pause
// between one track and the next. It is nil when no delay is set, and every
// method of a nil pacer does nothing, so the callers do not ask.
//
// The pause is counted from the end of a track to the first request of the
// next one, so the next link is asked for after the wait and used at once.
// What goes on inside one track — a quality fallback, a renewed link, a
// retry — is not paused.
//
// Its length is drawn anew each time, between half the delay and one and a
// half times it: the average is the delay asked for, and no two requests
// are a fixed interval apart.
type pacer struct {
	delay time.Duration
	slot  chan struct{} // held by the track in flight

	mu   sync.Mutex
	next time.Time // nothing new is asked of Qobuz before it

	// The wait going on, for the countdown: the track it is for ("" when
	// it is not one track's: between albums, a loose track) and its end.
	// until is zero when nothing waits.
	who   string
	until time.Time
	// onWait, when set, is told of every wait as it starts.
	onWait func(until time.Time)

	// Replaced by tests: the wait itself, and how long it is.
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(delay time.Duration) time.Duration
}

func newPacer(delay time.Duration) *pacer {
	if delay <= 0 {
		return nil
	}
	return &pacer{
		delay:  delay,
		slot:   make(chan struct{}, 1),
		sleep:  sleepCtx,
		jitter: jitterDelay,
	}
}

// jitterDelay returns a duration between delay/2 and 3·delay/2.
func jitterDelay(delay time.Duration) time.Duration {
	return delay/2 + rand.N(delay)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pause waits out what is left of the pause after the last mark. It is the
// whole of the pacing where things already go one at a time: between
// albums, and between the tracks of a dry run.
//
// who is the id of the track that waits, for its bar to say so; "" when no
// bar is there to say it.
func (p *pacer) pause(ctx context.Context, who string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	until := p.next
	wait := time.Until(until)
	p.next = time.Time{} // spent: it is waited out once, here
	if wait > 0 {
		p.who, p.until = who, until
	}
	p.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	if p.onWait != nil {
		p.onWait(until)
	}
	err := p.sleep(ctx, wait)
	p.mu.Lock()
	p.who, p.until = "", time.Time{}
	p.mu.Unlock()
	return err
}

// remaining is how long the track who still has to wait, zero when it is
// not the one waiting. The bars ask on every repaint.
func (p *pacer) remaining(who string) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.until.IsZero() || p.who != who {
		return 0
	}
	return max(0, time.Until(p.until))
}

// countdown is how a wait is shown: in whole seconds, rounded up, so that
// it never says 0 while there is still some of it left.
func countdown(left time.Duration) int {
	return int((left + time.Second - 1) / time.Second)
}

// mark starts a pause: something was just asked of Qobuz, or a download
// just ended. A second mark replaces the first, it does not add to it.
func (p *pacer) mark() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.next = time.Now().Add(p.jitter(p.delay))
	p.mu.Unlock()
}

// start is called by a pipeline's resolver before a track's first request.
// It waits for the track before it to be done with, then for the pause. On
// an error the slot is not held. Every start that succeeds is paired with
// one finish or one release, or the next track waits for ever.
func (p *pacer) start(ctx context.Context, who string) error {
	if p == nil {
		return nil
	}
	select {
	case p.slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := p.pause(ctx, who); err != nil {
		<-p.slot
		return err
	}
	return nil
}

// finish ends a track that asked something of Qobuz: the pause starts.
func (p *pacer) finish() {
	if p == nil {
		return
	}
	p.mark()
	<-p.slot
}

// release ends a track that asked nothing of Qobuz: no pause is owed.
func (p *pacer) release() {
	if p == nil {
		return
	}
	<-p.slot
}
