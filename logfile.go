package main

// The log file with three guards (Peter, 2026-12-01, after a sender log had grown to 49 MB in minutes: the
// muxer repeated one refusal 335 000 times):
//   - size: at logMaxSize the file becomes <log>.old (only one old file), also while the program runs;
//   - repeats: lines that differ only in numbers or addresses are written logRepeatMax times per minute,
//     the rest is counted and summed up in one line (20: start-up with 4 receivers stays complete);
//   - age: entries older than logMaxAge go away by themselves (a too old file is changed, a too old .old deleted).
// Each file in the projects fastvideo_sender, fastvideo_receiver and fastvideo_streamer is the same.

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
)

const (
	logMaxSize   = 5 << 20
	logMaxAge    = 14 * 24 * time.Hour
	logRepeatMax = 20
	logWindow    = time.Minute
)

// numbers and hex runs (pointers like 000000a38263bf40) do not make a line different
var logNoise = regexp.MustCompile(`[0-9a-fA-F]*[0-9][0-9a-fA-F]*`)

type logBurst struct {
	order   int
	n       int
	example string
}

type logFile struct {
	mu      sync.Mutex
	path    string
	f       *os.File
	size    int64
	oldest  time.Time // time of the first entry in the current file
	window  time.Time
	bursts  map[string]*logBurst
	now     func() time.Time // for tests
	stopped chan struct{}
	closed  bool
}

// openLogFile opens (or creates) the log at path and keeps it within the limits from then on.
func openLogFile(path string) (*logFile, error) {
	l := &logFile{path: path, bursts: map[string]*logBurst{}, now: time.Now, stopped: make(chan struct{})}
	if err := l.open(); err != nil {
		return nil, err
	}
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				l.mu.Lock()
				l.tidy()
				l.mu.Unlock()
			case <-l.stopped:
				return
			}
		}
	}()
	return l, nil
}

func (l *logFile) open() error {
	now := l.now()
	if old, err := os.Stat(l.path + ".old"); err == nil && now.Sub(old.ModTime()) > logMaxAge {
		os.Remove(l.path + ".old")
	}
	if st, err := os.Stat(l.path); err == nil {
		first := firstLogTime(l.path, st.ModTime())
		if st.Size() >= logMaxSize || now.Sub(first) > logMaxAge {
			l.rotate()
		}
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	st, _ := f.Stat()
	l.f, l.size, l.oldest, l.window = f, st.Size(), now, now
	if st.Size() > 0 {
		l.oldest = firstLogTime(l.path, st.ModTime())
	}
	return nil
}

// firstLogTime reads the date of the first line ("2006/01/02 15:04:05 ..."), otherwise the given fallback.
func firstLogTime(path string, fallback time.Time) time.Time {
	f, err := os.Open(path)
	if err != nil {
		return fallback
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadString('\n')
	if len(line) >= 19 {
		if t, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.Local); err == nil {
			return t
		}
	}
	return fallback
}

// rotate turns the current file into the one .old file (the previous .old goes).
func (l *logFile) rotate() {
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
	os.Remove(l.path + ".old")
	os.Rename(l.path, l.path+".old")
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.stopped:
	default:
		close(l.stopped)
	}
	l.flushBursts()
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// Write gets one complete line from the log package ("2006/01/02 15:04:05 message\n").
func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tidy()
	msg := string(p)
	if len(msg) > 20 {
		msg = msg[20:] // the date and time do not count
	}
	key := logNoise.ReplaceAllString(msg, "#")
	b := l.bursts[key]
	if b == nil {
		b = &logBurst{order: len(l.bursts), example: string(p)}
		l.bursts[key] = b
	}
	b.n++
	if b.n <= logRepeatMax {
		l.write(p)
	}
	return len(p), nil
}

// tidy closes the repeat window (writing the sums) and keeps size and age within the limits.
func (l *logFile) tidy() {
	if l.closed {
		return
	}
	now := l.now()
	if now.Sub(l.window) >= logWindow {
		l.flushBursts()
		l.window = now
	}
	if l.f != nil && (l.size >= logMaxSize || now.Sub(l.oldest) > logMaxAge) {
		l.rotate()
	}
	if l.f == nil {
		l.open() // also after a failed open: tried again with the next line
	}
}

func (l *logFile) flushBursts() {
	type sum struct {
		order int
		text  string
	}
	var sums []sum
	for _, b := range l.bursts {
		if b.n > logRepeatMax {
			ex := b.example
			if len(ex) > 20 {
				ex = ex[20:]
			}
			sums = append(sums, sum{b.order, fmt.Sprintf("%s %d more lines like this in the last minute (not written): %s",
				l.now().Format("2006/01/02 15:04:05"), b.n-logRepeatMax, ex)})
		}
	}
	for i := 1; i < len(sums); i++ {
		for j := i; j > 0 && sums[j].order < sums[j-1].order; j-- {
			sums[j], sums[j-1] = sums[j-1], sums[j]
		}
	}
	for _, s := range sums {
		t := s.text
		if t[len(t)-1] != '\n' {
			t += "\n"
		}
		l.write([]byte(t))
	}
	l.bursts = map[string]*logBurst{}
}

func (l *logFile) write(p []byte) {
	if l.f == nil {
		return
	}
	n, _ := l.f.Write(p)
	l.size += int64(n)
}
