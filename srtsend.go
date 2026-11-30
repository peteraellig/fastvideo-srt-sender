package main

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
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
	PaceMs    int     `json:"pace_ms"`  // CBR: reserve waiting in the pacer
	Overflow  uint64  `json:"overflow"` // TS chunks dropped because the network did not keep up
	Reconnect int     `json:"reconnects"`
	Bytes     uint64  `json:"bytes"` // on the wire, including headers and retransmissions
	Lost      uint64  `json:"lost"`  // packets the receiver reported missing
	BufMs     uint64  `json:"buf_ms"` // unacknowledged data in the send buffer
}

// Sender is the SRT caller of one tile. It always calls; while there is no connection the picture is not
// kept back (old video is worthless), the receiver starts again at the next keyframe.
type Sender struct {
	tile     int
	cfg      TileConfig
	queue    chan []byte
	quit     chan struct{}
	done     chan struct{}
	stats    atomic.Pointer[SendStats]
	drops    netDrops
	connMu   sync.Mutex
	conn     srt.Conn
}

func newSender(tile int, cfg TileConfig) *Sender {
	s := &Sender{tile: tile, cfg: cfg, queue: make(chan []byte, 4096), quit: make(chan struct{}), done: make(chan struct{})}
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
	return &st
}

func (s *Sender) stop() {
	close(s.quit)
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
		st.Mbps, st.RTTMs = 0, 0
	}
	s.stats.Store(&st)
}

func (s *Sender) loop() {
	defer close(s.done)
	backoff := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second}
	attempt, reconnects := 0, 0
	for {
		select {
		case <-s.quit:
			s.setState("stopped", "", 0, reconnects)
			return
		default:
		}
		c := srt.DefaultConfig()
		c.StreamId = s.cfg.StreamID
		c.Passphrase = s.cfg.Passphrase
		// The caller decides the key length; a listener (SRT Bridge, receiver) takes it from the handshake.
		if s.cfg.Passphrase != "" && (s.cfg.KeyLen == 24 || s.cfg.KeyLen == 32) {
			c.PBKeylen = s.cfg.KeyLen
		}
		lat := time.Duration(s.cfg.LatencyMs) * time.Millisecond
		c.ReceiverLatency, c.PeerLatency = lat, lat
		conn, err := srt.Dial("srt", targetAddr(s.cfg.Host, s.cfg.Port), c)
		if err != nil {
			s.setState("connecting", err.Error(), 0, reconnects)
			s.drain()
			select {
			case <-s.quit:
				s.setState("stopped", "", 0, reconnects)
				return
			case <-time.After(backoff[min(attempt, len(backoff)-1)]):
			}
			attempt++
			continue
		}
		log.Printf("tile %d: connected to %s (stream id %q)", s.tile+1, targetAddr(s.cfg.Host, s.cfg.Port), s.cfg.StreamID)
		s.connMu.Lock()
		s.conn = conn
		s.connMu.Unlock()
		attempt = 0
		s.drain() // what piled up while connecting is stale
		s.setState("connected", "", time.Now().Unix(), reconnects)
		err = s.pump(conn)
		conn.Close()
		s.connMu.Lock()
		s.conn = nil
		s.connMu.Unlock()
		reconnects++
		msg := "connection lost"
		if err != nil {
			msg = err.Error()
		}
		log.Printf("tile %d: %s", s.tile+1, msg)
		s.setState("connecting", msg, 0, reconnects)
	}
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

// pump sends 1316-byte payloads (7 TS packets); the media process writes whole TS packets.
func (s *Sender) pump(conn srt.Conn) error {
	const payload = 1316
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	// CBR tiles go out evenly through the pacer; VBR tiles as they come.
	var pace *pacer
	var due <-chan time.Time
	if s.cfg.CBR {
		pace = newPacer(transportRate(s.cfg))
		t := time.NewTicker(pacerTick)
		defer t.Stop()
		due = t.C
	}
	var st srt.Statistics
	lastAt, lastBytes := time.Now(), uint64(0)
	lastDropped := uint64(0) // SRT counts from the start of each connection
	for {
		select {
		case <-s.quit:
			return nil
		case <-tick.C:
			conn.Stats(&st)
			cur := *s.stats.Load()
			if d := time.Since(lastAt).Seconds(); d > 0 && st.Accumulated.ByteSent >= lastBytes {
				cur.Mbps = float64(st.Accumulated.ByteSent-lastBytes) * 8 / 1e6 / d
			}
			lastAt, lastBytes = time.Now(), st.Accumulated.ByteSent
			cur.Bytes, cur.Lost, cur.BufMs = st.Accumulated.ByteSent, st.Accumulated.PktSendLoss, st.Instantaneous.MsSendBuf
			cur.RTTMs = st.Instantaneous.MsRTT
			cur.Sent = st.Accumulated.PktSent
			cur.Retrans = st.Accumulated.PktRetrans
			if n := st.Accumulated.PktSendDrop; n > lastDropped {
				s.drops.add(n-lastDropped, 0, time.Now())
				lastDropped = n
			}
			cur.Queue = len(s.queue)
			if pace != nil {
				cur.PaceMs = int(float64(pace.waiting()) / pace.rate * 1000)
			}
			s.stats.Store(&cur)
		case <-due:
			kept, err := pace.send(conn, payload)
			if err != nil {
				return err
			}
			if !kept {
				s.drops.add(0, 1, time.Now())
			}
		case b := <-s.queue:
			if pace != nil {
				pace.add(b)
				continue
			}
			// Each block from the muxer is a whole number of TS packets (it flushes after every packet),
			// so it goes out at once: up to 1316 bytes per SRT packet, the last one may be shorter.
			for len(b) > 0 {
				n := min(len(b), payload)
				if _, err := conn.Write(b[:n]); err != nil {
					return err
				}
				b = b[n:]
			}
		}
	}
}
