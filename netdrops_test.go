package main

import (
	"testing"
	"time"
)

func TestNetDrops(t *testing.T) {
	var d netDrops
	at := func(s int) time.Time { return time.Unix(int64(1000+s), 0) }
	check := func(s int, srt, overflow uint64) {
		t.Helper()
		if a, b := d.values(at(s)); a != srt || b != overflow {
			t.Fatalf("at %d s: SRT %d overflow %d, expected %d and %d", s, a, b, srt, overflow)
		}
	}
	check(0, 0, 0)
	d.add(5, 0, at(1))
	d.add(0, 1, at(30))
	check(89, 5, 1) // 59 s after the newest drop
	check(90, 0, 0) // one minute without a new one
	d.add(2, 0, at(100))
	d.add(0, 0, at(150)) // nothing new does not restart the minute
	check(160, 0, 0)
	d.add(3, 0, at(200))
	d.add(1, 0, at(270)) // after a quiet minute the count starts again
	check(271, 1, 0)
	d.reset()
	check(272, 0, 0)
	d.add(0, 4, at(273))
	check(274, 0, 4)
}
