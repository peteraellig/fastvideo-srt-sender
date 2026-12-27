package main

import (
	"log"
	"sync"
	"time"
)

// netDropQuiet: so long without a new net drop, and the counter of a send tile goes back to 0. Mostly this clears
// what piles up while a connection starts. The log keeps what was cleared.
const netDropQuiet = time.Minute

// netDrops counts what a send tile shows as "Net drops", in its two parts: packets SRT gave up (srt) and data
// thrown away because the network did not keep up (overflow). Both also go back to 0 on a double click.
type netDrops struct {
	mu            sync.Mutex
	tile          int
	srt, overflow uint64
	last          time.Time // the newest drop
}

func (d *netDrops) add(srt, overflow uint64, now time.Time) {
	if srt == 0 && overflow == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expire(now)
	d.srt += srt
	d.overflow += overflow
	d.last = now
}

func (d *netDrops) values(now time.Time) (srt, overflow uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expire(now)
	return d.srt, d.overflow
}

func (d *netDrops) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clear("by hand")
}

func (d *netDrops) expire(now time.Time) {
	if now.Sub(d.last) >= netDropQuiet {
		d.clear("after 1 minute without a new one")
	}
}

func (d *netDrops) clear(why string) {
	if d.srt == 0 && d.overflow == 0 {
		return
	}
	log.Printf("tile %d: net drops set back to 0 %s (were: SRT %d, overflow %d)", d.tile+1, why, d.srt, d.overflow)
	d.srt, d.overflow = 0, 0
}

// quietCount shows a running counter of a receive tile (decode errors, SRT drops) the way "Net drops" works for a send
// tile: after netDropQuiet without a new one it shows 0 again, so what piled up while the stream started does not
// stay on the tile for hours. The counter itself keeps counting; only the shown value starts over (Peter's rule).
type quietCount struct {
	base, last uint64
	changed    time.Time
}

// shown takes the current value of the counter and returns what the tile shows. what/tile only go to the log.
func (q *quietCount) shown(cur uint64, now time.Time, what string, tile int) uint64 {
	if cur < q.last || cur < q.base { // the counter started over (new media process, new connection)
		q.base, q.last, q.changed = 0, cur, now
	}
	if cur != q.last {
		q.last, q.changed = cur, now
	}
	if cur > q.base && now.Sub(q.changed) >= netDropQuiet {
		log.Printf("receiver %d: %s set back to 0 after 1 minute without a new one (were: %d)", tile+1, what, cur-q.base)
		q.base = cur
	}
	return cur - q.base
}
