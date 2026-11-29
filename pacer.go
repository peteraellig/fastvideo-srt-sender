package main

import (
	"time"

	srt "github.com/datarhei/gosrt"
)

// The muxer pads a CBR stream to a fixed transport rate, but it hands the bytes over in bursts, one picture at a
// time (measured with black picture: 3.8 .. 14.6 Mbit/s per 100 ms for a 9.2 Mbit/s stream). The pacer holds a
// short reserve and sends the SRT packets evenly at that rate.
const (
	pacerReserve = 120 * time.Millisecond // added delay: covers the bursts, also a large key picture
	pacerTick    = 2 * time.Millisecond
)

// transportRate is the fixed rate of a CBR tile in bytes per second; the same formula as in media.cpp (muxrate).
func transportRate(t TileConfig) float64 {
	tracks, _ := soundTracks(t.Sound)
	return (float64(t.Kbps)*1.12 + float64(len(tracks)*t.AudioKbps)*1.2) * 1000 / 8
}

type pacer struct {
	rate   float64
	data   []byte
	head   int
	primed bool
	credit float64
	last   time.Time
}

func newPacer(rate float64) *pacer { return &pacer{rate: rate, last: time.Now()} }

func (p *pacer) waiting() int { return len(p.data) - p.head }

func (p *pacer) add(b []byte) {
	if p.head > 0 && p.head >= len(p.data)/2 {
		p.data = p.data[:copy(p.data, p.data[p.head:])]
		p.head = 0
	}
	p.data = append(p.data, b...)
}

// send writes the packets that are due now. It reports false when more than one second was waiting, which was
// thrown away (the network does not keep up).
func (p *pacer) send(conn srt.Conn, payload int) (kept bool, err error) {
	now := time.Now()
	dt := now.Sub(p.last).Seconds()
	p.last = now
	target := p.rate * pacerReserve.Seconds()
	waiting := float64(p.waiting())
	if waiting > p.rate {
		p.data, p.head, p.primed, p.credit = p.data[:0], 0, false, 0
		return false, nil
	}
	if !p.primed {
		if waiting < target {
			return true, nil
		}
		p.primed = true
	}
	// A gentle correction keeps the reserve: the capture clock and the PC clock are never exactly alike.
	correct := max(-0.03, min(0.03, (waiting-target)/p.rate/4))
	if waiting > 3*target {
		correct = 0.25
	}
	p.credit = min(p.credit+dt*p.rate*(1+correct), float64(8*payload)) // never a long catch-up burst
	for p.credit >= float64(payload) && p.waiting() >= payload {
		if _, err := conn.Write(p.data[p.head : p.head+payload]); err != nil {
			return true, err
		}
		p.head += payload
		p.credit -= float64(payload)
	}
	return true, nil
}
