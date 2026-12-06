// Package ledger keeps the record of track/getFileUrl requests: one line per
// request sent, in a file next to the config. It is what the usage command
// reads, and what a daily budget is counted from.
//
// Why that request: an account was blocked (2026-12-05) and nobody outside
// Qobuz knows what is counted. The audio itself comes from a CDN that sees
// no account, so the guess is the number of links an account asks for. Only
// the number: a listener who skips through long tracks asks for hours of
// audio in minutes, so the length of a track says nothing.
package ledger

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FileName is the ledger's name inside the config directory.
const FileName = "usage.log"

// Day is the window a daily budget is counted over: the last 24 hours, not
// the calendar day, which would allow two budgets either side of midnight.
const Day = 24 * time.Hour

// Entry is one track/getFileUrl request.
type Entry struct {
	Time    time.Time
	TrackID string
	Format  int // the format_id asked for
}

// Ledger appends to the file and keeps the last day's requests in memory.
// A nil Ledger records nothing and has used nothing.
type Ledger struct {
	path string
	now  func() time.Time // replaced by tests

	mu     sync.Mutex
	recent []time.Time // the requests of the last Day, oldest first
	err    error       // the first failure to write
}

// Open reads the ledger at path, which need not exist yet, and returns it
// ready to record. Requests made by another run after this point are not
// seen: two runs at once can overshoot a budget between them.
func Open(path string) (*Ledger, error) {
	l := &Ledger{path: path, now: time.Now}
	entries, err := Read(path)
	if err != nil {
		return nil, err
	}
	cutoff := l.now().Add(-Day)
	for _, e := range entries {
		if e.Time.After(cutoff) {
			l.recent = append(l.recent, e.Time)
		}
	}
	return l, nil
}

// Read returns every entry of the ledger at path, oldest first; none when
// the file does not exist. A line that cannot be read is left out.
func Read(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open usage ledger: %w", err)
	}
	defer f.Close()

	var entries []Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if e, ok := parseLine(sc.Text()); ok {
			entries = append(entries, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read usage ledger: %w", err)
	}
	return entries, nil
}

// A line is "<RFC 3339 time, UTC> TAB <track id> TAB <format id>".
func parseLine(line string) (Entry, bool) {
	fields := strings.Split(strings.TrimSpace(line), "\t")
	if len(fields) != 3 {
		return Entry{}, false
	}
	t, err := time.Parse(time.RFC3339, fields[0])
	if err != nil {
		return Entry{}, false
	}
	format, err := strconv.Atoi(fields[2])
	if err != nil {
		return Entry{}, false
	}
	return Entry{t, fields[1], format}, true
}

// Record notes one track/getFileUrl request, made now. It is called as the
// request goes out, whatever the answer turns out to be: Qobuz saw it.
//
// A failure to write does not stop the request: it is kept for Err, and the
// request still counts for this run.
func (l *Ledger) Record(trackID string, format int) {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	l.recent = append(l.recent, now)
	l.mu.Unlock()

	line := fmt.Sprintf("%s\t%s\t%d\n", now.UTC().Format(time.RFC3339), trackID, format)
	if err := appendLine(l.path, line); err != nil {
		l.mu.Lock()
		if l.err == nil {
			l.err = err
		}
		l.mu.Unlock()
	}
}

// appendLine writes one line at the end of the file. O_APPEND keeps the
// lines of two runs whole. The file says what was downloaded and when: it is
// the user's alone.
func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open usage ledger: %w", err)
	}
	_, err = f.WriteString(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write usage ledger: %w", err)
	}
	return nil
}

// Err is the first failure to write the ledger, nil when there was none.
func (l *Ledger) Err() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// Used is how many requests were made in the last Day.
func (l *Ledger) Used() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune()
	return len(l.recent)
}

// prune drops what is older than a Day. The caller holds the lock.
func (l *Ledger) prune() {
	cutoff := l.now().Add(-Day)
	i := 0
	for i < len(l.recent) && !l.recent[i].After(cutoff) {
		i++
	}
	l.recent = l.recent[i:]
}

// Count is how many of entries fall in the window that ends at now, and how
// many different tracks they were for.
func Count(entries []Entry, now time.Time, window time.Duration) (requests, tracks int) {
	cutoff := now.Add(-window)
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Time.After(cutoff) && !e.Time.After(now) {
			requests++
			seen[e.TrackID] = true
		}
	}
	return requests, len(seen)
}

// Report writes what the usage command prints: the requests of the last
// hour, day, week and month as of now, and the different tracks they were
// for. The two differ by the quality fallbacks, the renewed links and the
// tracks asked about more than once.
func Report(w io.Writer, entries []Entry, now time.Time) {
	if len(entries) == 0 {
		fmt.Fprintln(w, "No track requests recorded yet.")
		return
	}
	fmt.Fprintf(w, "%-14s %9s %9s\n", "", "requests", "tracks")
	for _, row := range []struct {
		name   string
		window time.Duration
	}{
		{"Last hour", time.Hour},
		{"Last 24 hours", Day},
		{"Last 7 days", 7 * Day},
		{"Last 30 days", 30 * Day},
	} {
		requests, tracks := Count(entries, now, row.window)
		fmt.Fprintf(w, "%-14s %9d %9d\n", row.name, requests, tracks)
	}
	requests, tracks := Count(entries, now, now.Sub(entries[0].Time)+time.Second)
	fmt.Fprintf(w, "%-14s %9d %9d   since %s\n", "All recorded", requests, tracks, entries[0].Time.Local().Format("2006-01-02"))
}

// BudgetError says a daily budget is spent: Used requests were made in the
// last Day against a Limit, and the oldest of them stops counting at Free.
// It is one line, for the footer of the TUI.
type BudgetError struct {
	Used, Limit int
	Free        time.Time
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("daily budget reached: %d of %d track requests were made in the last 24 hours; the next one frees up at %s",
		e.Used, e.Limit, e.Free.Local().Format("15:04 on 2 Jan"))
}

// Check returns a *BudgetError when limit or more requests were made in the
// last Day, and nil while there is room for one more. A limit of zero or
// less is no budget.
func (l *Ledger) Check(limit int) error {
	if l == nil || limit <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune()
	used := len(l.recent)
	if used < limit {
		return nil
	}
	// Room for one more comes when used-limit+1 of them are a Day old.
	return &BudgetError{Used: used, Limit: limit, Free: l.recent[used-limit].Add(Day)}
}
