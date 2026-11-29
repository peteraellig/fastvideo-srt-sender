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
