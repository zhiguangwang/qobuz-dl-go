package ledger

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// at is a ledger whose clock the test moves.
func at(t *testing.T, path string, now *time.Time) *Ledger {
	t.Helper()
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	l.now = func() time.Time { return *now }
	return l
}

// TestLedger: what is recorded is one line per request in the file, counts
// for a Day and no longer, and is there for the run that comes after.
func TestLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.FixedZone("CST", 8*3600))
	l := at(t, path, &now)
	if got := l.Used(); got != 0 {
		t.Fatalf("a new ledger has used %d", got)
	}

	l.Record("101", 27)
	now = now.Add(time.Hour)
	l.Record("101", 7) // a quality fallback: the same track, another request
	l.Record("Café", 6)
	if got := l.Used(); got != 3 {
		t.Errorf("Used() = %d after 3 requests, want 3", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// In UTC, so that a ledger read in another time zone counts the same.
	want := "2026-12-06T06:00:00Z\t101\t27\n2026-12-06T07:00:00Z\t101\t7\n2026-12-06T07:00:00Z\tCafé\t6\n"
	if string(data) != want {
		t.Errorf("the file holds\n%q\nwant\n%q", data, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("the file's mode is %v (%v), want 0600: it says what was downloaded and when", info.Mode().Perm(), err)
	}

	// 24 hours after the first request, to the second, it no longer counts.
	now = time.Date(2026, 12, 7, 13, 59, 59, 0, now.Location())
	if got := l.Used(); got != 3 {
		t.Errorf("one second short of a day: Used() = %d, want 3", got)
	}
	now = now.Add(time.Second)
	if got := l.Used(); got != 2 {
		t.Errorf("a day after the first request: Used() = %d, want 2", got)
	}

	// The next run starts from the file.
	next, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	next.now = func() time.Time { return now }
	if got := next.Used(); got != 2 {
		t.Errorf("reopened: Used() = %d, want 2", got)
	}
	entries, err := Read(path)
	if err != nil || len(entries) != 3 {
		t.Fatalf("Read = %d entries, %v; want 3", len(entries), err)
	}
	if e := entries[2]; e.TrackID != "Café" || e.Format != 6 || !e.Time.Equal(time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("third entry = %+v", e)
	}
}

// A nil ledger is what a caller without one holds.
func TestNilLedger(t *testing.T) {
	var l *Ledger
	l.Record("1", 27)
	if l.Used() != 0 || l.Err() != nil {
		t.Errorf("a nil ledger: Used() = %d, Err() = %v", l.Used(), l.Err())
	}
}

// TestReadSkipsWhatItCannotRead: a line cut short by a crash, or written by
// hand, must not take the rest of the ledger with it.
func TestReadSkipsWhatItCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	body := "2026-12-06T06:00:00Z\t101\t27\n" +
		"not a line\n" +
		"2026-12-06T06:00:01Z\t102\n" +
		"yesterday\t103\t27\n" +
		"2026-12-06T06:00:02Z\t104\thigh\n" +
		"\n" +
		"2026-12-06T06:00:03Z\t105\t6\r\n" +
		"2026-12-06T06:00:0"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.TrackID)
	}
	if got := strings.Join(ids, ","); got != "101,105" {
		t.Errorf("read tracks %s, want 101,105", got)
	}
	if entries, err := Read(filepath.Join(t.TempDir(), "none")); err != nil || len(entries) != 0 {
		t.Errorf("a ledger that does not exist: %d entries, %v", len(entries), err)
	}
}

// TestRecordFailureIsKept: a ledger that cannot be written does not stop the
// request, still counts it, and says so when asked.
func TestRecordFailureIsKept(t *testing.T) {
	now := time.Now()
	l := at(t, filepath.Join(t.TempDir(), "gone", FileName), &now) // no such folder
	l.Record("1", 27)
	l.Record("2", 27)
	if got := l.Used(); got != 2 {
		t.Errorf("Used() = %d, want 2: the requests were made", got)
	}
	if err := l.Err(); err == nil || !strings.Contains(err.Error(), "usage ledger") {
		t.Errorf("Err() = %v, want the failure to write", err)
	}
}

// Workers record at once: every line whole, none lost (run with -race).
func TestRecordFromSeveralGoroutines(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	now := time.Now()
	l := at(t, path, &now)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				l.Record("7", 27)
				l.Used()
			}
		})
	}
	wg.Wait()
	entries, err := Read(path)
	if err != nil || len(entries) != 400 || l.Used() != 400 {
		t.Errorf("%d lines read back (%v), Used() = %d; want 400 and 400", len(entries), err, l.Used())
	}
}

func TestCountAndReport(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration, id string) Entry { return Entry{now.Add(-d), id, 27} }
	entries := []Entry{
		ago(40*Day, "1"),
		ago(10*Day, "2"),
		ago(3*Day, "3"),
		ago(3*Day, "3"), // asked about twice
		ago(2*time.Hour, "4"),
		ago(30*time.Minute, "5"),
		ago(30*time.Minute, "5"),
		ago(time.Minute, "6"),
		ago(-time.Minute, "7"), // a clock that went back: not counted as past
	}
	for _, c := range []struct {
		window           time.Duration
		requests, tracks int
	}{
		{time.Hour, 3, 2},
		{Day, 4, 3},
		{7 * Day, 6, 4},
		{30 * Day, 7, 5},
	} {
		if r, tr := Count(entries, now, c.window); r != c.requests || tr != c.tracks {
			t.Errorf("Count over %v = %d requests, %d tracks; want %d, %d", c.window, r, tr, c.requests, c.tracks)
		}
	}

	var out bytes.Buffer
	Report(&out, entries, now)
	want := []string{
		"                requests    tracks",
		"Last hour              3         2",
		"Last 24 hours          4         3",
		"Last 7 days            6         4",
		"Last 30 days           7         5",
		"All recorded           8         6   since " + entries[0].Time.Local().Format("2006-01-02"),
	}
	if got := strings.Split(strings.TrimRight(out.String(), "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("report:\n%s\nwant:\n%s", out.String(), strings.Join(want, "\n"))
	}

	out.Reset()
	Report(&out, nil, now)
	if !strings.Contains(out.String(), "No track requests recorded yet") {
		t.Errorf("empty report: %q", out.String())
	}
}
