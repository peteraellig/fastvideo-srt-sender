// Package datalink is one side of the data channel of SRT Bridge: tally, talkback and PTZ between the control room
// (FastVideo Receiver) and the studio (FastVideo Sender). The bridge side and the frame format are described in
// srt_bridge\datahub.go. This package is the same in receiver and sender.
//
// One Link is one TCP connection (TLS, the certificate is checked by its fingerprint). It connects by itself and
// connects anew when nothing came for a while, when writing hangs, or when everything that arrives stays too old.
//
// Age of a frame: every frame carries the time of its sender. The clocks of two PCs differ, so the smallest
// (arrival - time stamp) seen from a source counts as "no delay", and what is above it is the age. After a hang TCP
// delivers everything at once; the age shows which frames of that are old.
package datalink

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Frame types.
const (
	Ping  = 1
	Pong  = 2
	Peers = 3 // from the bridge, once a second: JSON list of the names on the other side
	// Ask: "send me everything". Whoever connects sends it once; the other side answers with its whole present
	// state, like a key picture.
	Ask   = 4
	Tally = 10 // control room -> studio, payload see EncodeTally
	Audio = 20 // talkback, both ways on the channel "audio", payload see package talkback
	// 30 to 36: network of the cameras on the channel "lan", see package camnet
)

const (
	protocol   = "srt-bridge-data/1"
	headerSize = 20
	maxPayload = 4096
	pingEvery  = 500 * time.Millisecond
	dialLimit  = 5 * time.Second
	lateLimit  = 2 * time.Second // everything too old for this long: connect anew
)

var epoch = time.Now()

func now() uint64 { return uint64(time.Since(epoch).Microseconds()) + 1 }

// NewID names this program run, so that the bridge can replace a hanging connection of it.
func NewID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Address is a parsed link: srtdata://host:port/?key=...&fp=<SHA-256 of the certificate>
type Address struct {
	Host string // host:port
	Key  string
	fp   []byte
}

// Parse reads the link shown by SRT Bridge (Setup, Data channel).
func Parse(link string) (Address, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "srtdata" || u.Hostname() == "" || u.Port() == "" {
		return Address{}, errors.New("this is not a data channel link of SRT Bridge (srtdata://...)")
	}
	fp, err := hex.DecodeString(u.Query().Get("fp"))
	if err != nil || len(fp) != sha256.Size || u.Query().Get("key") == "" {
		return Address{}, errors.New("the link is not complete, copy it again in SRT Bridge")
	}
	return Address{Host: u.Host, Key: u.Query().Get("key"), fp: fp}, nil
}

// Frame is one received message.
type Frame struct {
	Type    byte
	Camera  byte
	Source  byte // number of the sending connection, given by the bridge
	Seq     uint32
	Payload []byte
	Age     time.Duration // how long it was under way beyond the fastest frame of this source
}

// Options of a Link. The callbacks run on the reading goroutine and must not wait.
type Options struct {
	Role    string // "control" or "studio"
	Channel string // "ctl", "audio" or "lan"
	ID      string // NewID, the same for all channels of a program
	Name    string
	// MaxAge: older frames are dropped and counted; 0 = keep all.
	MaxAge     time.Duration
	OnFrame    func(Frame)
	OnConnect  func()      // connected; Ask has been sent
	OnLost     func(error) // the connection ended or could not be made
	WriteLimit time.Duration
	Silence    time.Duration // nothing came for this long: connect anew
}

// Status for the interface.
type Status struct {
	Connected bool     `json:"connected"`
	Error     string   `json:"error"`
	Peers     []string `json:"peers"` // names on the other side
	RTTms     float64  `json:"rtt_ms"`
	Late      uint64   `json:"late"`     // frames dropped because of their age
	Connects  int      `json:"connects"` // successful connections since the start
}

type Link struct {
	o      Options
	cancel context.CancelFunc
	done   chan struct{}

	mu  sync.Mutex
	st  Status
	out chan []byte // nil = not connected
	seq uint32

	since time.Time // of the present connection
	flows map[flowKey]*flow
}

type flowKey struct {
	in  bool
	typ byte
}

type flow struct {
	frames, bytes uint64
	at            time.Time
}

// Flow counts the frames of one type in one direction since the link was started, for showing what comes and goes.
type Flow struct {
	In     bool   `json:"in"`
	Type   byte   `json:"type"`
	Frames uint64 `json:"frames"`
	Bytes  uint64 `json:"bytes"`
	AgoMS  int64  `json:"ago_ms"` // since the last one
}

// count is called with mu held.
func (l *Link) count(in bool, typ byte, payload int) {
	if l.flows == nil {
		l.flows = map[flowKey]*flow{}
	}
	f := l.flows[flowKey{in, typ}]
	if f == nil {
		f = &flow{}
		l.flows[flowKey{in, typ}] = f
	}
	f.frames++
	f.bytes += uint64(headerSize + payload)
	f.at = time.Now()
}

// Traffic returns the counters in no particular order.
func (l *Link) Traffic() []Flow {
	l.mu.Lock()
	defer l.mu.Unlock()
	list := []Flow{}
	for k, f := range l.flows {
		list = append(list, Flow{k.in, k.typ, f.frames, f.bytes, time.Since(f.at).Milliseconds()})
	}
	return list
}

// Start connects and stays connected until Close.
func Start(a Address, o Options) *Link {
	if o.WriteLimit == 0 {
		o.WriteLimit = 2 * time.Second
		if o.Channel == "audio" {
			o.WriteLimit = 200 * time.Millisecond
		}
	}
	if o.Silence == 0 {
		o.Silence = 2 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{o: o, cancel: cancel, done: make(chan struct{})}
	go l.run(ctx, a)
	return l
}

func (l *Link) Close() { l.cancel(); <-l.done }

func (l *Link) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.st
	s.Peers = append([]string{}, s.Peers...)
	return s
}

// HasPeers: connected, and somebody is on the other side. After a break both sides come back at almost the same time,
// but the bridge names the other one only once a second; so a new connection counts as "yes" until it is known.
func (l *Link) HasPeers() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.Connected && (len(l.st.Peers) > 0 || time.Since(l.since) < 1500*time.Millisecond)
}

// Send queues one frame; false = not connected, or the connection takes nothing at the moment.
func (l *Link) Send(typ, camera byte, payload []byte) bool {
	if len(payload) > maxPayload {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.out == nil {
		return false
	}
	b := make([]byte, headerSize, headerSize+len(payload))
	b[0], b[1] = typ, camera
	binary.BigEndian.PutUint16(b[4:], uint16(len(payload)))
	l.seq++
	binary.BigEndian.PutUint32(b[8:], l.seq)
	binary.BigEndian.PutUint64(b[12:], now())
	select {
	case l.out <- append(b, payload...):
		l.count(false, typ, len(payload))
		return true
	default:
		return false
	}
}

var errRefused = errors.New("refused")

func (l *Link) run(ctx context.Context, a Address) {
	defer close(l.done)
	wait := time.Duration(0)
	for {
		began := time.Now()
		connected, err := l.session(ctx, a)
		if ctx.Err() != nil {
			return
		}
		l.mu.Lock()
		l.st.Connected, l.st.Peers, l.st.RTTms, l.st.Error = false, nil, 0, err.Error()
		l.mu.Unlock()
		if l.o.OnLost != nil {
			l.o.OnLost(err)
		}
		// A connection that held is replaced at once; attempts that fail wait a little longer each time.
		switch {
		case errors.Is(err, errRefused):
			wait = 3 * time.Second
		case connected && time.Since(began) > 3*time.Second:
			wait = 0
		default:
			wait = min(max(2*wait, 250*time.Millisecond), 2*time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func dial(ctx context.Context, a Address, o Options) (*tls.Conn, *bufio.Reader, error) {
	ctx, cancel := context.WithTimeout(ctx, dialLimit)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		// The bridge makes its certificate itself, so no authority knows it: the fingerprint from the link decides.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			return checkCert(cs.PeerCertificates[0], a.fp)
		},
	}}
	nc, err := d.DialContext(ctx, "tcp", a.Host)
	if err != nil {
		return nil, nil, err
	}
	c := nc.(*tls.Conn)
	c.SetDeadline(time.Now().Add(dialLimit))
	q := url.Values{"role": {o.Role}, "chan": {o.Channel}, "id": {o.ID}, "name": {o.Name}}
	_, err = fmt.Fprintf(c, "GET /data?%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n",
		q.Encode(), a.Host, strings.NewReplacer("\r", "", "\n", "").Replace(a.Key), protocol)
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		c.Close()
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return nil, nil, fmt.Errorf("%w: the key is not valid any more, paste the new link", errRefused)
		case http.StatusNotFound:
			return nil, nil, fmt.Errorf("%w: the data channel is switched off in SRT Bridge", errRefused)
		case http.StatusBadRequest:
			return nil, nil, fmt.Errorf("%w: SRT Bridge is older than this program, install the same version", errRefused)
		case http.StatusConflict:
			return nil, nil, fmt.Errorf("%w: %s", errRefused, strings.TrimSpace(string(b)))
		}
		return nil, nil, fmt.Errorf("%w: SRT Bridge answered %s", errRefused, res.Status)
	}
	c.SetDeadline(time.Time{})
	return c, r, nil
}

func checkCert(cert *x509.Certificate, fp []byte) error {
	sum := sha256.Sum256(cert.Raw)
	if subtle.ConstantTimeCompare(sum[:], fp) != 1 {
		return errors.New("this is not the SRT Bridge of the link (certificate changed): paste the link again")
	}
	return nil
}

func (l *Link) session(ctx context.Context, a Address) (connected bool, err error) {
	c, r, err := dial(ctx, a, l.o)
	if err != nil {
		return false, err
	}
	if l.o.Channel == "audio" {
		if tc, ok := c.NetConn().(*net.TCPConn); ok {
			tc.SetWriteBuffer(16 << 10) // sound must not pile up in Windows either
		}
	}
	out := make(chan []byte, 64)
	sctx, end := context.WithCancel(ctx)
	defer end()
	context.AfterFunc(sctx, func() { c.Close() })
	l.mu.Lock()
	l.out = out
	l.st.Connected, l.st.Error = true, ""
	l.st.Connects++
	l.since = time.Now()
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.out = nil
		l.mu.Unlock()
	}()

	var werr error
	written := make(chan struct{})
	go func() {
		defer close(written)
		defer end()
		for {
			select {
			case <-sctx.Done():
				return
			case b := <-out:
				c.SetWriteDeadline(time.Now().Add(l.o.WriteLimit))
				if _, werr = c.Write(b); werr != nil {
					return
				}
			}
		}
	}()
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			l.Send(Ping, 0, nil)
			select {
			case <-sctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	l.Send(Ask, 0, nil)
	if l.o.OnConnect != nil {
		l.o.OnConnect()
	}
	err = l.read(c, r)
	stopped := sctx.Err() != nil
	end()
	<-written
	if stopped && werr != nil {
		err = fmt.Errorf("sending hangs: %w", werr)
	}
	return true, err
}

func (l *Link) read(c net.Conn, r *bufio.Reader) error {
	ages := ageMeter{}
	head := make([]byte, headerSize)
	var lateSince time.Time
	for {
		c.SetReadDeadline(time.Now().Add(l.o.Silence))
		if _, err := io.ReadFull(r, head); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return fmt.Errorf("nothing came for %s", l.o.Silence)
			}
			return err
		}
		n := int(binary.BigEndian.Uint16(head[4:]))
		if n > maxPayload {
			return errors.New("frame too long")
		}
		f := Frame{Type: head[0], Camera: head[1], Source: head[2], Seq: binary.BigEndian.Uint32(head[8:]), Payload: make([]byte, n)}
		if _, err := io.ReadFull(r, f.Payload); err != nil {
			return err
		}
		l.mu.Lock()
		l.count(true, f.Type, n)
		l.mu.Unlock()
		at, stamp := now(), binary.BigEndian.Uint64(head[12:])
		switch f.Type {
		case Pong:
			l.mu.Lock()
			// The clock of Windows can stand still for half a millisecond; 0 stays "not measured yet".
			l.st.RTTms = max(float64(at-stamp)/1000, 0.1)
			l.mu.Unlock()
			continue
		case Peers:
			var names []string
			json.Unmarshal(f.Payload, &names)
			l.mu.Lock()
			l.st.Peers = names
			l.mu.Unlock()
			continue
		}
		f.Age = ages.age(f.Source, at, stamp)
		if l.o.MaxAge > 0 && f.Age > l.o.MaxAge {
			l.mu.Lock()
			l.st.Late++
			l.mu.Unlock()
			if lateSince.IsZero() {
				lateSince = time.Now()
			} else if time.Since(lateSince) > lateLimit {
				return errors.New("everything arrives too late")
			}
			continue
		}
		lateSince = time.Time{}
		if l.o.OnFrame != nil {
			l.o.OnFrame(f)
		}
	}
}

// ageMeter keeps, per source, the smallest difference between arrival and time stamp.
type ageMeter map[byte]*struct {
	base int64
	at   uint64
}

func (m ageMeter) age(src byte, at, stamp uint64) time.Duration {
	diff := int64(at) - int64(stamp)
	b := m[src]
	if b == nil {
		b = &struct {
			base int64
			at   uint64
		}{diff, at}
		m[src] = b
	}
	// The two clocks drift apart by a few ten us per second at most; the base follows slowly.
	b.base += int64(at-b.at) / 5000
	b.at = at
	b.base = min(b.base, diff)
	return time.Duration(diff-b.base) * time.Microsecond
}

// Tally states of a camera.
const (
	Off     = 0
	Preview = 1
	Program = 2
)

// EncodeTally: valid = the mixer is connected; one state per camera.
func EncodeTally(valid bool, states []byte) []byte {
	b := []byte{0, byte(len(states))}
	if valid {
		b[0] = 1
	}
	return append(b, states...)
}

// DecodeTally is the counterpart; ok = false for a payload that is no tally.
func DecodeTally(b []byte) (valid bool, states []byte, ok bool) {
	if len(b) < 2 || len(b) != 2+int(b[1]) {
		return false, nil, false
	}
	for _, s := range b[2:] {
		if s > Program {
			return false, nil, false
		}
	}
	return b[0] == 1, b[2:], true
}
