package main

import (
	"bytes"
	"sync/atomic"
	"time"
)

// Key picture on request (Peter 2026-12-03, «Weg 2»): with the "request" setting the encoder sends no periodic key
// picture at all, so nothing pumps or jolts and no large picture holds the stream back. A key picture comes when the
// encoder starts, when a caller connects, and when the receiving side asks for one over the same SRT connection
// (SRT carries data both ways). The receiving side asks at the start and whenever data went missing (gap in a TS
// continuity counter, packets SRT gave up, the decoder process restarted), until a key picture has arrived.
// Only fastvideo programs ask; SRT Bridge does not pass the request back to the sender.
// This file is the same in fastvideo SRT streamer, sender and receiver.

// keyRequestMsg is the payload the receiving side sends back. It is not a TS packet (no 0x47 at the start), so a
// sender that does not know it can not mistake it for video.
var keyRequestMsg = []byte("FVKEYREQ1")

// isKeyRequest: true for a payload sent by askForKey.
func isKeyRequest(b []byte) bool { return bytes.HasPrefix(b, keyRequestMsg) }

// keyLimiter lets one key picture through per interval (a burst of requests gives one key picture).
type keyLimiter struct {
	last atomic.Int64 // unix nano of the last key picture let through
}

func (l *keyLimiter) allow(now time.Time, every time.Duration) bool {
	last := l.last.Load()
	if now.UnixNano()-last < int64(every) {
		return false
	}
	return l.last.CompareAndSwap(last, now.UnixNano())
}

// tsWatch follows a TS stream as it arrives: continuity counter gaps (data lost) and key pictures (IDR, for HEVC
// also CRA/BLA) of the video stream, found through PAT and PMT.
type tsWatch struct {
	cc       [8192]int8 // last continuity counter per PID, -1 = none yet
	pmtPID   int        // -1 until the PAT was seen
	videoPID int        // -1 until the PMT was seen
	hevc     bool
}

func newTSWatch() *tsWatch {
	w := &tsWatch{pmtPID: -1, videoPID: -1}
	for i := range w.cc {
		w.cc[i] = -1
	}
	return w
}

// scan looks at whole TS packets in b (an SRT payload holds up to seven). gap: a continuity counter jumped;
// key: a key picture of the video stream starts in b.
func (w *tsWatch) scan(b []byte) (gap, key bool) {
	for len(b) >= 188 {
		p := b[:188]
		b = b[188:]
		if p[0] != 0x47 {
			continue
		}
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		pusi := p[1]&0x40 != 0
		afc := (p[3] >> 4) & 3
		cc := int8(p[3] & 0x0F)
		i := 4
		discontinuity := false
		if afc&2 != 0 {
			alen := int(p[4])
			if alen > 0 && 5 < len(p) && p[5]&0x80 != 0 {
				discontinuity = true
			}
			i = 5 + alen
		}
		if pid == 0x1FFF || afc&1 == 0 || i >= 188 {
			continue // null packets and packets without payload do not count
		}
		if prev := w.cc[pid]; prev >= 0 && !discontinuity && cc != prev && cc != (prev+1)&0x0F {
			gap = true
		}
		w.cc[pid] = cc
		payload := p[i:]
		switch {
		case pid == 0 && pusi:
			w.readPAT(payload)
		case pid == w.pmtPID && pusi:
			w.readPMT(payload)
		case pid == w.videoPID:
			if w.hasKeyNAL(payload) {
				key = true
			}
		}
	}
	return gap, key
}

// section returns the PSI section after the pointer field, or nil.
func section(payload []byte) []byte {
	if len(payload) < 1 || 1+int(payload[0]) >= len(payload) {
		return nil
	}
	s := payload[1+int(payload[0]):]
	if len(s) < 3 {
		return nil
	}
	n := 3 + (int(s[1]&0x0F)<<8 | int(s[2]))
	if n > len(s) {
		return nil // longer than one packet: not written by our muxer, ignored
	}
	return s[:n]
}

func (w *tsWatch) readPAT(payload []byte) {
	s := section(payload)
	if len(s) < 12 || s[0] != 0x00 {
		return
	}
	for j := 8; j+4 <= len(s)-4; j += 4 {
		program := int(s[j])<<8 | int(s[j+1])
		if program != 0 {
			w.pmtPID = int(s[j+2]&0x1F)<<8 | int(s[j+3])
			return
		}
	}
}

func (w *tsWatch) readPMT(payload []byte) {
	s := section(payload)
	if len(s) < 16 || s[0] != 0x02 {
		return
	}
	infoLen := int(s[10]&0x0F)<<8 | int(s[11])
	for j := 12 + infoLen; j+5 <= len(s)-4; {
		streamType := s[j]
		pid := int(s[j+1]&0x1F)<<8 | int(s[j+2])
		esLen := int(s[j+3]&0x0F)<<8 | int(s[j+4])
		switch streamType {
		case 0x1B: // H.264
			w.videoPID, w.hevc = pid, false
			return
		case 0x24: // H.265
			w.videoPID, w.hevc = pid, true
			return
		}
		j += 5 + esLen
	}
}

// hasKeyNAL: a NAL unit of a key picture starts in this packet payload (a start code split across two packets is
// missed; the next key picture or request catches up).
func (w *tsWatch) hasKeyNAL(payload []byte) bool {
	for j := 0; j+3 < len(payload); j++ {
		if payload[j] != 0 || payload[j+1] != 0 || payload[j+2] != 1 {
			continue
		}
		h := payload[j+3]
		if w.hevc {
			if t := (h >> 1) & 0x3F; t >= 16 && t <= 21 {
				return true
			}
		} else if h&0x1F == 5 {
			return true
		}
	}
	return false
}
