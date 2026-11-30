package main

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
)

// RecvStats is what the receiving tile shows about its SRT connection.
type RecvStats struct {
	State     string  `json:"state"` // "connecting", "connected", "stopped"
	Error     string  `json:"error"`
	Since     int64   `json:"since"`
	Mbps      float64 `json:"mbps"`
	RTTMs     float64 `json:"rtt_ms"`
	Received  uint64  `json:"received"`
	Retrans   uint64  `json:"retrans"`
	Lost      uint64  `json:"lost"`
	Drops     uint64  `json:"drops"`
	Reconnect int     `json:"reconnects"`
	Bytes     uint64  `json:"bytes"`  // on the wire, including headers and retransmissions
	BufMs     uint64  `json:"buf_ms"` // data waiting in the receive buffer
}

// Receiver is the SRT caller of the receiving tile. It calls the listener (for example SRT Bridge with a stream ID)
// and hands every payload to feed, which pipes it into the media process.
type Receiver struct {
	cfg    ReceiverConfig
	feed   func([]byte) error
	quit   chan struct{}
	done   chan struct{}
	stats  atomic.Pointer[RecvStats]
	connMu sync.Mutex
	conn   srt.Conn
}

func newReceiver(cfg ReceiverConfig, feed func([]byte) error) *Receiver {
	r := &Receiver{cfg: cfg, feed: feed, quit: make(chan struct{}), done: make(chan struct{})}
	r.stats.Store(&RecvStats{State: "connecting"})
	go r.loop()
	return r
}

func (r *Receiver) stop() {
	close(r.quit)
	r.connMu.Lock()
	if r.conn != nil {
		r.conn.Close()
	}
	r.connMu.Unlock()
	<-r.done
}

func (r *Receiver) setState(state, errText string, since int64, reconnects int) {
	st := *r.stats.Load()
	st.State, st.Error, st.Since, st.Reconnect = state, errText, since, reconnects
	if state != "connected" {
		st.Mbps, st.RTTMs = 0, 0
	}
	r.stats.Store(&st)
}

func (r *Receiver) loop() {
	defer close(r.done)
	backoff := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second}
	attempt, reconnects := 0, 0
	for {
		select {
		case <-r.quit:
			r.setState("stopped", "", 0, reconnects)
			return
		default:
		}
		c := srt.DefaultConfig()
		c.StreamId = r.cfg.StreamID
		c.Passphrase = r.cfg.Passphrase
		if r.cfg.Passphrase != "" && (r.cfg.KeyLen == 24 || r.cfg.KeyLen == 32) {
			c.PBKeylen = r.cfg.KeyLen // the caller sets the key length, the listener takes it over
		}
		lat := time.Duration(r.cfg.LatencyMs) * time.Millisecond
		c.ReceiverLatency, c.PeerLatency = lat, lat
		conn, err := srt.Dial("srt", targetAddr(r.cfg.Host, r.cfg.Port), c)
		if err != nil {
			r.setState("connecting", err.Error(), 0, reconnects)
			select {
			case <-r.quit:
				r.setState("stopped", "", 0, reconnects)
				return
			case <-time.After(backoff[min(attempt, len(backoff)-1)]):
			}
			attempt++
			continue
		}
		log.Printf("receiver: connected to %s (stream id %q)", targetAddr(r.cfg.Host, r.cfg.Port), r.cfg.StreamID)
		r.connMu.Lock()
		r.conn = conn
		r.connMu.Unlock()
		attempt = 0
		r.setState("connected", "", time.Now().Unix(), reconnects)
		err = r.pump(conn)
		conn.Close()
		r.connMu.Lock()
		r.conn = nil
		r.connMu.Unlock()
		select {
		case <-r.quit:
			r.setState("stopped", "", 0, reconnects)
			return
		default:
		}
		reconnects++
		msg := "connection lost"
		if err != nil {
			msg = err.Error()
		}
		log.Printf("receiver: %s", msg)
		r.setState("connecting", msg, 0, reconnects)
		select {
		case <-r.quit:
			r.setState("stopped", "", 0, reconnects)
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// pump reads SRT payloads (up to 1316 bytes, whole TS packets) and passes them on until the connection ends.
func (r *Receiver) pump(conn srt.Conn) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var st srt.Statistics
		lastAt, lastBytes := time.Now(), uint64(0)
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				conn.Stats(&st)
				cur := *r.stats.Load()
				if d := time.Since(lastAt).Seconds(); d > 0 && st.Accumulated.ByteRecv >= lastBytes {
					cur.Mbps = float64(st.Accumulated.ByteRecv-lastBytes) * 8 / 1e6 / d
				}
				lastAt, lastBytes = time.Now(), st.Accumulated.ByteRecv
				cur.Bytes, cur.BufMs = st.Accumulated.ByteRecv, st.Instantaneous.MsRecvBuf
				cur.RTTMs = st.Instantaneous.MsRTT
				cur.Received = st.Accumulated.PktRecv
				cur.Retrans = st.Accumulated.PktRecvRetrans
				cur.Lost = st.Accumulated.PktRecvLoss
				cur.Drops = st.Accumulated.PktRecvDrop
				r.stats.Store(&cur)
			}
		}
	}()
	buf := make([]byte, 2048)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return err
		}
		if n > 0 {
			r.feed(buf[:n]) // dropped while the media process restarts; the decoder resyncs at the next keyframe
		}
	}
}
