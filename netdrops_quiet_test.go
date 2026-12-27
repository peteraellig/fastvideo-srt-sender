package main

import (
	"testing"
	"time"
)

func TestQuietCount(t *testing.T) {
	var q quietCount
	step := func(s int, cur, want uint64) {
		t.Helper()
		if got := q.shown(cur, time.Unix(int64(1000+s), 0), "decode errors", 0); got != want {
			t.Fatalf("at %d s with counter %d: shows %d, expected %d", s, cur, got, want)
		}
	}
	step(0, 0, 0)
	step(1, 20, 20)
	step(60, 20, 20) // 59 s later
	step(62, 20, 0)  // 61 s later
	step(63, 23, 3)  // three new ones
	step(64, 2, 2)   // the counter started over: new media process
	step(130, 2, 0)
	step(131, 2, 0)
}
