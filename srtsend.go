package main

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// SendStats is what a tile shows about its SRT connection.
type SendStats struct {
	State     string  `json:"state"` // "connecting", "connected", "stopped"
	Error     string  `json:"error"`
	Since     int64   `json:"since"`
	Mbps      float64 `json:"mbps"`
	RTTMs     float64 `json:"rtt_ms"`
	Sent      uint64  `json:"sent"`
	Retrans   uint64  `json:"retrans"`
	Drops     uint64  `json:"drops"`
	Queue     int     `json:"queue"`
	MaxMbps   float64 `json:"max_mbps"` // sending limit libsrt works with (input rate + overhead)
	Overflow  uint64  `json:"overflow"` // TS chunks dropped because libsrt did not take them in time
	Reconnect int     `json:"reconnects"`
	Bytes     uint64  `json:"bytes"`      // on the wire, including retransmissions
	Lost      uint64  `json:"lost"`       // packets the receiver reported missing
	BufMs     uint64  `json:"buf_ms"`     // unacknowledged data in the send buffer
	Latency   int     `json:"latency_ms"` // latency in use: the higher one of both sides
	KeyAsked  bool    `json:"key_asked"`  // the receiving side has asked for a key picture since the tile started (keyreq.go)
}

// srtPayload: 7 TS packets per SRT packet, as FFmpeg, vMix and OBS send.
const srtPayload = 1316

// transportRate is the fixed rate of a CBR tile in bytes per second; the same formula as in media.cpp (muxrate).
func transportRate(t TileConfig) float64 {
	tracks, _ := soundTracks(t.Sound)
	return (float64(t.Kbps)*1.12 + float64(len(tracks)*t.AudioKbps)*1.2) * 1000 / 8
}

// sendBuffer: 3 s at the sending limit (rate + 25 %) when that is more than libsrt's default (~12 MB), at most 36 MB.
func sendBuffer(rate float64) int {
	if b := rate * 1.25 * 3; b > 12e6 {
		return int(min(b, 36e6))
	}
	return 0
}

// Sender is the SRT caller of one tile, on libsrt. libsrt paces the packets itself (one by one in its sending
// thread, at most input rate + 25 %); this side only cuts the transport stream into 1316-byte packets.
// While there is no connection the picture is not kept back (old video is worthless).
type Sender struct {
	tile   int
	cfg    TileConfig
	queue  chan []byte
	quit   chan struct{}
	done   chan struct{}
	stats  atomic.Pointer[SendStats]
	keyReq func() // asks the media process for a key picture (keyreq.go)
	keyMu  sync.Mutex
	keys   keyLimiter
	keyLog time.Time
	asked  atomic.Bool
	after  <-chan struct{} // closed when what was stopping has ended (stopList)
	drops  netDrops
	connMu sync.Mutex
	conn   *srtConn
}

func newSender(tile int, cfg TileConfig, keyReq func(), after <-chan struct{}) *Sender {
	s := &Sender{tile: tile, cfg: cfg, keyReq: keyReq, after: after, queue: make(chan []byte, 4096), quit: make(chan struct{}), done: make(chan struct{})}
	s.drops.tile = tile
	s.stats.Store(&SendStats{State: "connecting"})
	go s.loop()
	return s
}

func (s *Sender) write(b []byte) {
	select {
	case s.queue <- b:
	default:
		if s.stats.Load().State == "connected" { // while calling, nothing is meant to arrive anywhere
			s.drops.add(0, 1, time.Now())
		}
	}
}

// snapshot: the connection values with the net drop counter as it stands now.
func (s *Sender) snapshot() *SendStats {
	st := *s.stats.Load()
	st.Drops, st.Overflow = s.drops.values(time.Now())
	st.KeyAsked = s.asked.Load()
	return &st
}

func (s *Sender) stop() {
	close(s.quit) // also ends a call that waits (srtDial)
	s.connMu.Lock()
	if s.conn != nil {
		s.conn.Close()
	}
	s.connMu.Unlock()
	<-s.done
}

func (s *Sender) setState(state, errText string, since int64, reconnects int) {
	st := *s.stats.Load()
	st.State, st.Error, st.Since, st.Reconnect = state, errText, since, reconnects
	if state != "connected" {
		st.Mbps, st.RTTMs, st.MaxMbps, st.BufMs = 0, 0, 0, 0
	}
	s.stats.Store(&st)
}

func (s *Sender) stopped() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

func (s *Sender) loop() {
	defer close(s.done)
	if !waitFor(s.after, s.quit) {
		return
	}
	who := fmt.Sprintf("tile %d", s.tile+1)
	var fails failLog
	var short shortLinks
	backoff := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second}
	attempt, reconnects := 0, 0
	rate := transportRate(s.cfg)
	for !s.stopped() {
		conn, err := srtDial(s.cfg.Host, s.cfg.Port, srtOptions{LatencyMs: s.cfg.LatencyMs, StreamID: s.cfg.StreamID,
			Passphrase: s.cfg.Passphrase, KeyLen: s.cfg.KeyLen, SndBuf: sendBuffer(rate)}, s.quit)
		var limit string
		if err == nil {
			if limit, err = conn.SetRate(s.cfg.CBR, rate); err != nil {
				conn.Close()
			}
		}
		if err != nil {
			if s.stopped() {
				break
			}
			fails.failed(who, err)
			s.setState("connecting", err.Error(), 0, reconnects)
			s.drain()
			select {
			case <-s.quit:
			case <-time.After(backoff[min(attempt, len(backoff)-1)]):
			}
			attempt++
			continue
		}
		s.connMu.Lock()
		s.conn = conn
		s.connMu.Unlock()
		if s.stopped() { // stop() may have looked before conn was set
			conn.Close()
			break
		}
		log.Printf("tile %d: connected to %s over libsrt (stream id %q, latency %d ms, limit %s)", s.tile+1, conn.Peer(), s.cfg.StreamID, s.cfg.LatencyMs, limit)
		attempt = 0
		fails.connected()
		at := time.Now()
		s.drain() // what piled up while connecting is stale
		s.setState("connected", "", time.Now().Unix(), reconnects)
		err = s.pump(conn)
		conn.Close()
		s.connMu.Lock()
		s.conn = nil
		s.connMu.Unlock()
		if s.stopped() {
			break
		}
		reconnects++
		msg := "connection lost"
		if err != nil {
			msg = err.Error()
		}
		wait, note := short.ended(time.Since(at))
		if note != "" {
			msg = note
		}
		if note == "" || short.n == shortLinkLimit {
			log.Printf("%s: %s", who, msg)
		}
		s.setState("connecting", msg, 0, reconnects)
		if wait > 0 {
			select {
			case <-s.quit:
			case <-time.After(wait):
			}
		}
	}
	s.setState("stopped", "", 0, reconnects)
}

func (s *Sender) drain() {
	for {
		select {
		case <-s.queue:
		default:
			return
		}
	}
}

// pump cuts the transport stream into 1316-byte packets. The muxer hands over whole TS packets, one picture or
// sound frame at a time; a rest shorter than 1316 bytes waits for the next block, at most 2 ms.
func (s *Sender) pump(conn *srtConn) error {
	s.forceKey("connected")
	// The receiving side asks for key pictures over the same connection (keyreq.go).
	go func() {
		buf := make([]byte, 1500)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			if isKeyRequest(buf[:n]) {
				s.asked.Store(true)
				s.forceKey("asked by the receiver")
			}
		}
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	flush := time.NewTimer(time.Hour)
	flush.Stop()
	defer flush.Stop()
	var rest [srtPayload]byte
	restLen := 0
	send := func(b []byte) error { _, err := conn.Write(b); return err }
	lastAt, lastBytes := time.Now(), uint64(0)
	lastDropped := uint64(0) // libsrt counts from the start of each connection
	for {
		select {
		case <-s.quit:
			return nil
		case <-tick.C:
			if !conn.Connected() {
				return errors.New("connection lost")
			}
			st, ok := conn.Stats()
			if !ok {
				continue
			}
			cur := *s.stats.Load()
			if d := time.Since(lastAt).Seconds(); d > 0 && st.bytesSent >= lastBytes {
				cur.Mbps = float64(st.bytesSent-lastBytes) * 8 / 1e6 / d
			}
			lastAt, lastBytes = time.Now(), st.bytesSent
			cur.Bytes, cur.Lost, cur.BufMs = st.bytesSent, st.pktSndLoss, uint64(st.sndBufMs)
			cur.RTTMs, cur.MaxMbps, cur.Latency = st.rttMs, st.maxMbps, st.sndTsbPdMs
			cur.Sent, cur.Retrans = st.pktSent, st.pktRetrans
			if st.pktSndDrop > lastDropped {
				// libsrt threw packets away that were too late to arrive within the latency
				s.drops.add(st.pktSndDrop-lastDropped, 0, time.Now())
				lastDropped = st.pktSndDrop
				s.forceKey("SRT dropped data")
			}
			cur.Queue = len(s.queue)
			s.stats.Store(&cur)
		case <-flush.C:
			if restLen > 0 {
				if err := send(rest[:restLen]); err != nil {
					return err
				}
				restLen = 0
			}
		case b := <-s.queue:
			if restLen > 0 {
				n := copy(rest[restLen:], b)
				restLen += n
				b = b[n:]
				if restLen < srtPayload {
					continue // the timer still runs
				}
				flush.Stop()
				if err := send(rest[:]); err != nil {
					return err
				}
				restLen = 0
			}
			for len(b) >= srtPayload {
				if err := send(b[:srtPayload]); err != nil {
					return err
				}
				b = b[srtPayload:]
			}
			if len(b) > 0 {
				restLen = copy(rest[:], b)
				flush.Reset(2 * time.Millisecond)
			}
		}
	}
}

// forceKey has the media process encode its next picture as a key picture, at most every 500 ms.
func (s *Sender) forceKey(why string) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	now := time.Now()
	if s.keyReq == nil || !s.keys.allow(now, 500*time.Millisecond) {
		return
	}
	s.keyReq()
	if now.Sub(s.keyLog) >= 10*time.Second {
		s.keyLog = now
		log.Printf("tile %d: key picture (%s; logged at most every 10 s)", s.tile+1, why)
	}
}
