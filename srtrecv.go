package main

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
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
	Latency   int     `json:"latency_ms"` // latency in use: the higher one of both sides
}

// Receiver is the SRT caller of the receiving tile, on libsrt (srtlib.go). It calls the listener (for example SRT Bridge with a stream ID)
// and hands every payload to feed, which pipes it into the media process.
type Receiver struct {
	cfg    ReceiverConfig
	feed   func([]byte) error
	quit   chan struct{}
	done   chan struct{}
	stats  atomic.Pointer[RecvStats]
	connMu sync.Mutex
	conn   *srtConn
	after  <-chan struct{} // closed when what was stopping has ended (stopList)
	starts func() uint64 // media process starts + its key picture wishes (keyreq.go, media.go keyEvents)
}

func newReceiver(cfg ReceiverConfig, feed func([]byte) error, starts func() uint64, after <-chan struct{}) *Receiver {
	r := &Receiver{after: after, starts: starts, cfg: cfg, feed: feed, quit: make(chan struct{}), done: make(chan struct{})}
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
	if !waitFor(r.after, r.quit) {
		return
	}
	who := "receiver"
	var fails failLog
	backoff := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second}
	attempt, reconnects := 0, 0
	for {
		select {
		case <-r.quit:
			r.setState("stopped", "", 0, reconnects)
			return
		default:
		}
		conn, err := srtDial(r.cfg.Host, r.cfg.Port, srtOptions{LatencyMs: r.cfg.LatencyMs, StreamID: r.cfg.StreamID,
			Passphrase: r.cfg.Passphrase, KeyLen: r.cfg.KeyLen}, r.quit)
		if err != nil {
			fails.failed(who, err)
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
		r.connMu.Lock()
		r.conn = conn
		r.connMu.Unlock()
		select {
		case <-r.quit: // stop() may have looked before conn was set
			conn.Close()
			r.setState("stopped", "", 0, reconnects)
			return
		default:
		}
		log.Printf("receiver: connected to %s over libsrt (stream id %q)", conn.Peer(), r.cfg.StreamID)
		attempt = 0
		fails.connected()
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
func (r *Receiver) pump(conn *srtConn) error {
	stop := make(chan struct{})
	defer close(stop)
	// Key picture on request (keyreq.go): ask at the start and after lost data until a key picture arrived.
	watch := newTSWatch()
	var wantKey atomic.Bool
	wantKey.Store(true)
	var asked keyLimiter
	var askMu sync.Mutex
	ask := func() {
		if asked.allow(time.Now(), time.Second) {
			askMu.Lock()
			conn.Write(keyRequestMsg)
			askMu.Unlock()
		}
	}
	ask()
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		lastDrops, lastStarts := uint64(0), uint64(0)
		if r.starts != nil {
			lastStarts = r.starts()
		}
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			st, _ := conn.Stats()
			if n := st.pktRcvDrop; n > lastDrops {
				lastDrops = n
				wantKey.Store(true)
			}
			if r.starts != nil {
				if n := r.starts(); n != lastStarts {
					lastStarts = n
					wantKey.Store(true)
				}
			}
			if wantKey.Load() {
				ask()
			}
		}
	}()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		lastAt, lastBytes := time.Now(), uint64(0)
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				st, ok := conn.Stats()
				if !ok {
					continue
				}
				cur := *r.stats.Load()
				if d := time.Since(lastAt).Seconds(); d > 0 && st.bytesRecv >= lastBytes {
					cur.Mbps = float64(st.bytesRecv-lastBytes) * 8 / 1e6 / d
				}
				lastAt, lastBytes = time.Now(), st.bytesRecv
				cur.Bytes, cur.BufMs = st.bytesRecv, uint64(st.rcvBufMs)
				cur.RTTMs, cur.Latency = st.rttMs, st.rcvTsbPdMs
				cur.Received = st.pktRecv
				cur.Retrans = st.pktRcvRetrans
				cur.Lost = st.pktRcvLoss
				cur.Drops = st.pktRcvDrop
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
			if gap, key := watch.scan(buf[:n]); gap {
				wantKey.Store(true)
				ask()
			} else if key {
				wantKey.Store(false)
			}
		}
	}
}
