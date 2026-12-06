package downloader

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vbauerster/mpb/v8"
)

// lockedBuffer is a terminal that only records: mpb's frames and the
// markers reach it from different goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// TestBarFramesAreHeld draws real bars and reads what reached the terminal:
// every repaint — mpb's "cursor up, erase to the end of the screen" and the
// rows after it — has to sit between a hold and a release, or the terminal
// may paint the erased screen. And the last hold has to be released.
func TestBarFramesAreHeld(t *testing.T) {
	term := &lockedBuffer{}
	d := &Downloader{}
	d.frames.out = term
	p := mpb.New(mpb.WithOutput(term), mpb.WithAutoRefresh(), mpb.WithRefreshRate(5*time.Millisecond))
	restore := d.withBars(p)

	bars := []ProgressBar{d.newBar(p, 0, 1, "Uno", "101"), d.newBar(p, 1, 2, "Dos", "102")}
	for _, b := range bars {
		b.SetTotal(100, false)
	}
	for range 10 {
		for _, b := range bars {
			b.IncrBy(10)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, b := range bars {
		b.SetTotal(100, true)
	}
	p.Wait()
	restore()

	// H hold, R release, F the start of a repaint, r a row of a bar.
	var seq strings.Builder
	for _, tok := range regexp.MustCompile(`\x1b\[\?2026h|\x1b\[\?2026l|\x1b\[\d+A\x1b\[J|Uno|Dos`).FindAllString(term.b.String(), -1) {
		switch {
		case tok == holdPaint:
			seq.WriteByte('H')
		case tok == releasePaint:
			seq.WriteByte('R')
		case strings.HasSuffix(tok, "J"):
			seq.WriteByte('F')
		default:
			seq.WriteByte('r')
		}
	}
	got := seq.String()
	if n := strings.Count(got, "F"); n < 3 {
		t.Fatalf("only %d repaints were drawn, the test saw nothing: %s", n, got)
	}
	// One frame per hold: its rows, and before them the erase of the frame
	// before, which the first frame has none of.
	if !regexp.MustCompile(`^(HF?(rr)?R)+$`).MatchString(got) {
		t.Errorf("a repaint or a row is outside a hold, or a hold is not released:\n%s", got)
	}
}

// TestBarCountsTheWaitDown draws two bars while the second waits its turn:
// its row says so in place of the figures, and the other row is as ever.
func TestBarCountsTheWaitDown(t *testing.T) {
	term := &lockedBuffer{}
	d := &Downloader{pace: newPacer(10 * time.Second)}
	d.frames.out = term
	d.pace.who, d.pace.until = "102", time.Now().Add(time.Hour)
	p := mpb.New(mpb.WithOutput(term), mpb.WithAutoRefresh(), mpb.WithRefreshRate(5*time.Millisecond), mpb.WithWidth(120))
	restore := d.withBars(p)
	bars := []ProgressBar{d.newBar(p, 0, 1, "Uno", "101"), d.newBar(p, 1, 2, "Dos", "102")}
	bars[0].SetTotal(100, false)
	bars[0].IncrBy(10)
	time.Sleep(50 * time.Millisecond)

	// The wait is over: the figures are back.
	d.pace.mu.Lock()
	d.pace.who, d.pace.until = "", time.Time{}
	d.pace.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	for _, b := range bars {
		b.SetTotal(100, true)
	}
	p.Wait()
	restore()

	rows := map[string][]string{} // title → its row in every frame
	for _, line := range strings.Split(term.b.String(), "\n") {
		for _, title := range []string{"Uno", "Dos"} {
			if strings.Contains(line, title) {
				rows[title] = append(rows[title], line)
			}
		}
	}
	if len(rows["Dos"]) < 4 {
		t.Fatalf("only %d frames drawn", len(rows["Dos"]))
	}
	if first := rows["Dos"][0]; !strings.Contains(first, "waiting 3600s") || strings.Contains(first, " / ") {
		t.Errorf("the waiting track's row should count down in place of its figures:\n%q", first)
	}
	if last := rows["Dos"][len(rows["Dos"])-1]; strings.Contains(last, "waiting") || !strings.Contains(last, " / ") {
		t.Errorf("after the wait the row should show its figures again:\n%q", last)
	}
	for _, row := range rows["Uno"] {
		if strings.Contains(row, "waiting") || !strings.Contains(row, " / ") {
			t.Fatalf("a track that is not waiting says it is, or lost its figures:\n%q", row)
		}
	}
}
