package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testLog(t *testing.T) (*logFile, *log.Logger, *time.Time, string) {
	path := filepath.Join(t.TempDir(), "test.log")
	l, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 1, 17, 21, 20, 0, time.Local)
	l.now = func() time.Time { return clock }
	l.window, l.oldest = clock, clock
	t.Cleanup(func() { l.Close() })
	lg := log.New(l, "", log.LstdFlags)
	return l, lg, &clock, path
}

// The flood of 2026-12-01: one muxer refusal with changing numbers, 335 000 times.
func TestLogRepeatsSummed(t *testing.T) {
	l, lg, clock, path := testLog(t)
	for i := 0; i < 10000; i++ {
		lg.Printf("media omt:X (vMix - Output 2): [mpegts @ 000000a38263bf40] non monotonically increasing dts to muxer in stream 1: 46252560 >= %d", 225000+i*1920)
	}
	lg.Printf("tile 1: connected to 192.168.1.10:9001")
	*clock = clock.Add(61 * time.Second)
	l.mu.Lock()
	l.tidy()
	l.mu.Unlock()
	b, _ := os.ReadFile(path)
	text := string(b)
	if n := strings.Count(text, "non monotonically"); n != logRepeatMax+1 { // logRepeatMax lines + the sum
		t.Fatalf("%d lines with the refusal, want %d:\n%s", n, logRepeatMax+1, text)
	}
	if !strings.Contains(text, fmt.Sprintf("%d more lines like this", 10000-logRepeatMax)) || !strings.Contains(text, "tile 1: connected") {
		t.Fatalf("sum or other line missing:\n%s", text)
	}
	if len(b) > 4000 {
		t.Fatalf("log has %d bytes", len(b))
	}
}

func TestLogSizeLimit(t *testing.T) {
	_, lg, _, path := testLog(t)
	line := strings.Repeat("x", 1000)
	for i := 0; i < 12000; i++ { // 12 MB of different lines
		lg.Printf("line %c%c%c %s", 'a'+i%26, 'a'+i/26%26, 'a'+i/676%26, line)
	}
	cur, err1 := os.Stat(path)
	old, err2 := os.Stat(path + ".old")
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if cur.Size() > logMaxSize+2000 || old.Size() > logMaxSize+2000 {
		t.Fatalf("sizes %d / %d", cur.Size(), old.Size())
	}
}

func TestLogAge(t *testing.T) {
	l, lg, clock, path := testLog(t)
	lg.Printf("first entry")
	*clock = clock.Add(logMaxAge + time.Hour)
	lg.Printf("two weeks later")
	cur, _ := os.ReadFile(path)
	old, _ := os.ReadFile(path + ".old")
	if strings.Contains(string(cur), "first entry") || !strings.Contains(string(old), "first entry") || !strings.Contains(string(cur), "two weeks later") {
		t.Fatalf("current:\n%s\nold:\n%s", cur, old)
	}
	// the .old goes once it is older than the limit (checked when the file is opened)
	l.Close()
	past := time.Now().Add(-logMaxAge - time.Hour)
	os.Chtimes(path+".old", past, past)
	l2, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if _, err := os.Stat(path + ".old"); err == nil {
		t.Fatal(".old still there")
	}
}

// A file left from an earlier run with an entry older than the limit is changed when the program starts.
func TestLogOldFileAtStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.log")
	old := time.Now().Add(-logMaxAge - 24*time.Hour).Format("2006/01/02 15:04:05")
	os.WriteFile(path, []byte(fmt.Sprintf("%s old entry\n", old)), 0o644)
	l, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cur, _ := os.ReadFile(path)
	if strings.Contains(string(cur), "old entry") {
		t.Fatal("old entry still in the current file")
	}
}
