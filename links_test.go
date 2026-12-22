package main

import (
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestShortLinks(t *testing.T) {
	var s shortLinks
	for i := 1; i <= 4; i++ {
		wait, note := s.ended(100 * time.Millisecond)
		if slow := i >= shortLinkLimit; (wait > 0) != slow || (note != "") != slow {
			t.Fatalf("short connection %d: wait %v, note %q", i, wait, note)
		}
	}
	if wait, _ := s.ended(time.Minute); wait != 0 {
		t.Fatal("a connection that worked must be called again at once")
	}
	if wait, _ := s.ended(100 * time.Millisecond); wait != 0 {
		t.Fatal("the count has to start again")
	}
}

func TestStopList(t *testing.T) {
	var l stopList
	if l.settled() != nil {
		t.Fatal("nothing is stopping")
	}
	release := make(chan struct{})
	t0 := time.Now()
	l.add(func() { <-release })
	l.add(func() { <-release })
	if time.Since(t0) > 100*time.Millisecond {
		t.Fatal("add must not wait")
	}
	quit := make(chan struct{})
	close(quit)
	if waitFor(l.settled(), quit) {
		t.Fatal("waitFor did not notice quit")
	}
	close(release)
	l.wait()
	if l.settled() != nil {
		t.Fatal("still something open")
	}
}

func TestStreamCommands(t *testing.T) {
	got := streamCommands(map[int]string{1: "a", 2: "b", 3: "c"}, map[int]string{1: "a", 2: "x", 4: "d"})
	if want := []string{"remove 2", "add x", "remove 3", "add d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
}

// The real media process: switching a second tile on, changing it and switching it off must not touch the first one.
func TestLiveTiles(t *testing.T) {
	if _, err := os.Stat(mediaExe()); err != nil {
		t.Skip("the media process is not built")
	}
	enc := os.Getenv("FV_TEST_ENC") // e.g. h264_nvenc; the software encoder runs on every PC
	if enc == "" {
		enc = "libopenh264"
	}
	spec := func(ch, kbps int) string {
		return fmt.Sprintf("ch=%d,enc=%s,w=640,h=360,kbps=%d,audio=0:1,abitrate=128,preset=p4,cbr=1,ir=0,key=1,vbv=200", ch, enc, kbps)
	}
	var mu sync.Mutex
	watch := map[int]*tsWatch{1: newTSWatch(), 2: newTSWatch()}
	gaps, bytes, last := map[int]int{}, map[int]int{}, map[int]time.Time{}
	var longest time.Duration // longest pause of tile 1
	onTS := func(ch int, b []byte) {
		mu.Lock()
		defer mu.Unlock()
		if gap, _ := watch[ch].scan(b); gap {
			gaps[ch]++
		}
		if ch == 1 && bytes[1] > 0 {
			longest = max(longest, time.Since(last[1]))
		}
		bytes[ch] += len(b)
		last[ch] = time.Now()
	}
	count := func(ch int) int { mu.Lock(); defer mu.Unlock(); return bytes[ch] }
	grows := func(ch int, what string) {
		t.Helper()
		from, end := count(ch), time.Now().Add(8*time.Second)
		for count(ch) < from+50000 {
			if time.Now().After(end) {
				t.Fatalf("%s: tile %d sends nothing", what, ch)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	m := startMedia("test", testSource, map[int]string{1: spec(1, 1500)}, onTS, nil)
	defer m.stop()
	grows(1, "start")
	m.setStreams(map[int]string{1: spec(1, 1500), 2: spec(2, 1500)})
	grows(2, "switched on")
	m.setStreams(map[int]string{1: spec(1, 1500), 2: spec(2, 900)})
	time.Sleep(500 * time.Millisecond)
	grows(2, "changed")
	m.setStreams(map[int]string{1: spec(1, 1500)})
	time.Sleep(time.Second)
	off := count(2)
	grows(1, "after switching off tile 2")
	if count(2) != off {
		t.Error("tile 2 still sends")
	}
	if n := m.starts.Load(); n != 1 {
		t.Errorf("the process was started %d times", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if gaps[1] != 0 {
		t.Errorf("tile 1 has %d gaps", gaps[1])
	}
	if longest > 300*time.Millisecond {
		t.Errorf("tile 1 paused for %v", longest)
	}
	t.Logf("longest pause of tile 1: %v", longest)
}
