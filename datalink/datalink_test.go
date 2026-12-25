package datalink

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// line is a stand-in for SRT Bridge behind a line that can be frozen: while it is, nothing gets through and nothing
// is lost, as with TCP after a lost packet.
type line struct {
	addr   string
	fp     string
	frozen atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn // connected sides (bridge end)
	joined atomic.Int32
}

func newLine(t *testing.T) *line {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	l := &line{fp: hex.EncodeToString(sum[:])}
	inner, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	outer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.addr = outer.Addr().String()
	t.Cleanup(func() { inner.Close(); outer.Close() })
	go func() {
		for {
			a, err := outer.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", inner.Addr().String())
			if err != nil {
				a.Close()
				return
			}
			go l.pipe(a, b)
			go l.pipe(b, a)
		}
	}()
	go func() {
		for {
			c, err := inner.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	return l
}

func (l *line) pipe(to, from net.Conn) {
	defer to.Close()
	defer from.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		for l.frozen.Load() {
			time.Sleep(5 * time.Millisecond)
		}
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (l *line) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	req, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	if req.Header.Get("Authorization") != "Bearer right" {
		io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
		return
	}
	io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+protocol+"\r\n\r\n")
	l.mu.Lock()
	l.conns = append(l.conns, c)
	src := byte(len(l.conns))
	l.mu.Unlock()
	l.joined.Add(1)
	for {
		b := make([]byte, headerSize)
		if _, err := io.ReadFull(r, b); err != nil {
			return
		}
		b = append(b, make([]byte, binary.BigEndian.Uint16(b[4:]))...)
		if _, err := io.ReadFull(r, b[headerSize:]); err != nil {
			return
		}
		b[2] = src
		l.mu.Lock()
		for i, o := range l.conns {
			if b[0] == Ping && o == c {
				b[0] = Pong
				o.Write(b)
				b[0] = Ping
			} else if b[0] != Ping && o != c {
				l.conns[i].Write(b)
			}
		}
		l.mu.Unlock()
	}
}

func (l *line) address(t *testing.T, key string) Address {
	a, err := Parse(fmt.Sprintf("srtdata://%s/?key=%s&fp=%s", l.addr, key, l.fp))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func until(t *testing.T, what string, limit time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("not within %s: %s", limit, what)
}

func TestParse(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	for _, bad := range []string{"", "http://x:1/?key=a&fp=" + fp, "srtdata://x/?key=a&fp=" + fp, "srtdata://x:1/?fp=" + fp, "srtdata://x:1/?key=a&fp=abcd"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
	if a, err := Parse(" srtdata://203.0.113.5:21101/?key=a-_b&fp=" + fp + "\n"); err != nil || a.Host != "203.0.113.5:21101" || a.Key != "a-_b" {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestTallyPayload(t *testing.T) {
	valid, s, ok := DecodeTally(EncodeTally(true, []byte{0, 1, 2, 0}))
	if !ok || !valid || string(s) != "\x00\x01\x02\x00" {
		t.Fatal(valid, s, ok)
	}
	for _, bad := range [][]byte{nil, {1}, {1, 4, 0}, {1, 1, 9}} {
		if _, _, ok := DecodeTally(bad); ok {
			t.Errorf("accepted: %v", bad)
		}
	}
}

// Whoever connects asks for everything; a wrong key or another certificate is refused in words.
func TestConnect(t *testing.T) {
	t.Parallel()
	l := newLine(t)
	var asked atomic.Int32
	ctl := Start(l.address(t, "right"), Options{Role: "control", Channel: "ctl", ID: NewID(), OnFrame: func(f Frame) {
		if f.Type == Ask {
			asked.Add(1)
		}
	}})
	defer ctl.Close()
	until(t, "control room connected", 3*time.Second, func() bool { return ctl.Status().Connected })
	st := Start(l.address(t, "right"), Options{Role: "studio", Channel: "ctl", ID: NewID()})
	defer st.Close()
	until(t, "the studio asked for everything", 3*time.Second, func() bool { return asked.Load() == 1 })
	until(t, "round trip measured", 3*time.Second, func() bool { return st.Status().RTTms > 0 })

	wrong := Start(l.address(t, "wrong"), Options{Role: "studio", Channel: "ctl", ID: NewID()})
	defer wrong.Close()
	until(t, "wrong key named", 3*time.Second, func() bool { return strings.Contains(wrong.Status().Error, "key") })
	other := l.address(t, "right")
	other.fp = make([]byte, 32)
	fake := Start(other, Options{Role: "studio", Channel: "ctl", ID: NewID()})
	defer fake.Close()
	until(t, "wrong certificate named", 3*time.Second, func() bool { return strings.Contains(fake.Status().Error, "certificate") })
}

// A hang of one second: TCP delivers everything at once afterwards. The old frames are dropped, the new ones come.
func TestShortHang(t *testing.T) {
	t.Parallel()
	l := newLine(t)
	var got, oldest atomic.Int64
	rx := Start(l.address(t, "right"), Options{Role: "studio", Channel: "audio", ID: NewID(), MaxAge: 300 * time.Millisecond, OnFrame: func(f Frame) {
		if f.Type == 20 {
			got.Add(1)
			oldest.Store(max(oldest.Load(), int64(f.Age)))
		}
	}})
	defer rx.Close()
	// The sending side keeps its connection: only what is under way hangs.
	tx := Start(l.address(t, "right"), Options{Role: "control", Channel: "audio", ID: NewID(), WriteLimit: 5 * time.Second})
	defer tx.Close()
	until(t, "both connected", 3*time.Second, func() bool { return rx.Status().Connected && tx.Status().Connected })
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				tx.Send(20, 1, make([]byte, 80))
			}
		}
	}()
	until(t, "sound arrives", 3*time.Second, func() bool { return got.Load() > 20 })
	l.frozen.Store(true)
	time.Sleep(time.Second)
	before := got.Load()
	l.frozen.Store(false)
	until(t, "sound goes on", time.Second, func() bool { return got.Load() > before+10 })
	s := rx.Status()
	if s.Late < 20 {
		t.Errorf("only %d old frames dropped", s.Late)
	}
	if s.Connects != 1 {
		t.Errorf("a short hang must not cost the connection (%d)", s.Connects)
	}
	if d := time.Duration(oldest.Load()); d > 300*time.Millisecond {
		t.Errorf("a frame %s old was handed on", d)
	}
}

// A long hang: the side gives up after Silence and is back soon after the line is.
func TestLongHang(t *testing.T) {
	t.Parallel()
	l := newLine(t)
	var lost atomic.Int32
	rx := Start(l.address(t, "right"), Options{Role: "studio", Channel: "ctl", ID: NewID(), OnLost: func(error) { lost.Add(1) }})
	defer rx.Close()
	until(t, "connected", 3*time.Second, func() bool { return rx.Status().Connected })
	time.Sleep(200 * time.Millisecond)
	l.frozen.Store(true)
	until(t, "the hang is noticed", 3*time.Second, func() bool { return lost.Load() > 0 })
	if e := rx.Status().Error; !strings.Contains(e, "nothing came") {
		t.Errorf("reason: %q", e)
	}
	l.frozen.Store(false)
	until(t, "connected again", 6*time.Second, func() bool { return rx.Status().Connected })
}

func TestAge(t *testing.T) {
	m := ageMeter{}
	const ms = 1000
	at := uint64(1_000_000)
	for i := uint64(0); i < 50; i++ { // the other clock is far away; 5 ms jitter
		if a := m.age(1, at+i*20*ms+i%5*ms, 77_000_000+i*20*ms); a > 5*time.Millisecond {
			t.Fatalf("frame %d: %s", i, a)
		}
	}
	if a := m.age(1, at+50*20*ms+700*ms, 77_000_000+50*20*ms); a < 695*time.Millisecond || a > 705*time.Millisecond {
		t.Fatalf("700 ms late shown as %s", a)
	}
	if a := m.age(2, at, 5); a != 0 {
		t.Fatalf("another source starts with %s", a)
	}
}
