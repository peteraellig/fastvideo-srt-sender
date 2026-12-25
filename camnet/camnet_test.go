package camnet

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type frame struct {
	typ, cam byte
	p        []byte
	at       time.Time
}

// wire is the data channel in between: a queue each way, with a delay and a switch that holds everything back.
type wire struct {
	mu      sync.Mutex
	hold    bool
	delay   time.Duration
	control *Control
	studio  *Studio
	down    chan frame
	up      chan frame
	quit    chan struct{}
	events  []string
	// most data frames that were waiting at once
	most int
}

func (w *wire) held() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.hold }
func (w *wire) set(hold bool) {
	w.mu.Lock()
	w.hold = hold
	w.mu.Unlock()
}

func (w *wire) send(ch chan frame) func(typ, cam byte, p []byte) bool {
	return func(typ, cam byte, p []byte) bool {
		select {
		case ch <- frame{typ, cam, bytes.Clone(p), time.Now()}:
			w.mu.Lock()
			w.most = max(w.most, len(ch))
			w.mu.Unlock()
			return true
		default:
			return false
		}
	}
}

func (w *wire) carry(ch chan frame, to func(frame, time.Duration)) {
	for {
		select {
		case <-w.quit:
			return
		case f := <-ch:
			for w.held() || time.Since(f.at) < w.delay {
				time.Sleep(time.Millisecond)
			}
			to(f, time.Since(f.at)-w.delay)
		}
	}
}

// Addresses of this run: the tests of receiver and sender may run at the same time.
var (
	own    = fmt.Sprintf("127.%d.%d.", 1+os.Getpid()>>2%250, 1+os.Getpid()>>10%250)
	camIP  = own + "41"
	roomIP = own + "42"
)

func newWire(t *testing.T, delay time.Duration) *wire {
	t.Helper()
	w := &wire{delay: delay, down: make(chan frame, 64), up: make(chan frame, 64), quit: make(chan struct{})}
	event := func(s string) { w.mu.Lock(); w.events = append(w.events, s); w.mu.Unlock() }
	w.control = NewControl(Options{Send: w.send(w.down), Event: event})
	w.studio = NewStudio(Options{Send: w.send(w.up), Event: event})
	go w.carry(w.down, func(f frame, age time.Duration) { w.studio.Receive(f.typ, f.cam, f.p, age) })
	go w.carry(w.up, func(f frame, _ time.Duration) { w.control.Receive(f.typ, f.cam, f.p) })
	w.studio.Set([Cameras]string{camIP})
	w.control.Set([Cameras]string{roomIP})
	t.Cleanup(func() { w.control.Close(); w.studio.Close(); close(w.quit) })
	if k := w.control.Status().Cams[0]; !k.Ready || len(k.Closed) > 0 {
		t.Fatalf("ports not open: %+v", k)
	}
	return w
}

// camera answers VISCA like a real one and notes what it was told.
type camera struct {
	mu   sync.Mutex
	got  []string
	seqs []uint32
	conn net.PacketConn
}

func newCamera(t *testing.T, port int) *camera {
	t.Helper()
	conn, err := net.ListenPacket("udp4", fmt.Sprintf("%s:%d", camIP, port))
	if err != nil {
		t.Fatal(err)
	}
	c := &camera{conn: conn}
	t.Cleanup(func() { conn.Close() })
	go func() {
		b := make([]byte, 2000)
		for {
			n, from, err := conn.ReadFrom(b)
			if err != nil {
				return
			}
			msg, headed := viscaSplit(b[:n])
			c.mu.Lock()
			c.got = append(c.got, fmt.Sprintf("%x", msg))
			if headed {
				c.seqs = append(c.seqs, binary.BigEndian.Uint32(b[4:]))
			}
			c.mu.Unlock()
			ack := []byte{0x90, 0x41, 0xff}
			if headed {
				h := append([]byte{1, 0x11, 0, 3}, b[4:8]...)
				ack = append(h, ack...)
			}
			conn.WriteTo(ack, from)
		}
	}()
	return c
}

func (c *camera) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.got...)
}

func headed(seq uint32, m string) []byte {
	b := []byte{1, 0, 0, byte(len(m))}
	return append(binary.BigEndian.AppendUint32(b, seq), m...)
}

const (
	left     = "\x81\x01\x06\x01\x08\x08\x01\x03\xff"
	halt     = "\x81\x01\x06\x01\x08\x08\x03\x03\xff"
	zoomIn   = "\x81\x01\x04\x07\x25\xff"
	preset   = "\x81\x01\x04\x3f\x02\x05\xff"
	ownHalt  = "810106010101" + "0303ff"
	ownZoom  = "8101040700ff"
	haltText = "810106010808" + "0303ff"
)

func until(t *testing.T, what string, limit time.Duration, f func() bool) time.Duration {
	t.Helper()
	at := time.Now()
	for !f() {
		if time.Since(at) > limit {
			t.Fatalf("not within %v: %s", limit, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return time.Since(at)
}

func dialRoom(t *testing.T, port int) net.Conn {
	t.Helper()
	c, err := net.Dial("udp4", net.JoinHostPort(roomIP, fmt.Sprint(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func answer(t *testing.T, c net.Conn) []byte {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, 100)
	n, err := c.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	return b[:n]
}

func TestViscaThroughAndStop(t *testing.T) {
	w := newWire(t, 20*time.Millisecond)
	cam := newCamera(t, 52381)
	c := dialRoom(t, 52381)
	c.Write(headed(7, left))
	if a := answer(t, c); binary.BigEndian.Uint32(a[4:]) != 7 {
		t.Fatalf("answer %x", a)
	}
	if !w.studio.Info().Cams[0].Moving {
		t.Fatal("not seen as moving")
	}
	time.Sleep(1500 * time.Millisecond) // the line is good: a long drive must not be stopped
	if g := cam.list(); len(g) != 1 {
		t.Fatalf("a good line stopped the camera: %v", g)
	}

	w.set(true) // the line hangs
	took := until(t, "safety stop", 2*time.Second, func() bool { return len(cam.list()) >= 2 })
	t.Logf("stopped after %v", took)
	c.Write(headed(8, zoomIn)) // goes out while it hangs: too old when it arrives
	time.Sleep(900 * time.Millisecond)
	c.Write(headed(9, halt))
	if g := cam.list(); len(g) != 4 || g[1] != ownHalt || g[2] != ownHalt || g[3] != ownHalt {
		t.Fatalf("stop three times expected: %v", g)
	}
	w.set(false)
	until(t, "the stop of the controller", time.Second, func() bool { return len(cam.list()) == 5 })
	if g := cam.list(); g[4] != haltText {
		t.Fatalf("old drive command not thrown away: %v", g)
	}
	// The controller gets the answers to its own commands only, with its own numbers.
	if a := answer(t, c); binary.BigEndian.Uint32(a[4:]) != 9 {
		t.Fatalf("answer %x", a)
	}
	cam.mu.Lock()
	for i := 1; i < len(cam.seqs); i++ {
		if cam.seqs[i] <= cam.seqs[i-1] {
			t.Errorf("numbers do not rise: %v", cam.seqs)
		}
	}
	cam.mu.Unlock()
	if n := w.studio.Info().Cams[0].Stopped; n != 1 {
		t.Fatalf("%d stops counted", n)
	}
	c.Write(headed(10, left)) // and it goes on
	if a := answer(t, c); binary.BigEndian.Uint32(a[4:]) != 10 {
		t.Fatalf("answer %x", a)
	}
}

func TestStopOnLostAndBare(t *testing.T) {
	w := newWire(t, 0)
	cam := newCamera(t, 1259)
	c := dialRoom(t, 1259)
	c.Write([]byte(zoomIn))
	answer(t, c)
	w.studio.Lost()
	until(t, "stop", 300*time.Millisecond, func() bool { return len(cam.list()) >= 2 })
	if g := cam.list(); g[1] != ownZoom {
		t.Fatalf("%v", g)
	}
	time.Sleep(100 * time.Millisecond)
	// A preset ends by itself: it must be finished also when the line is lost.
	n := len(cam.list())
	c.Write([]byte(left))
	c.Write([]byte(preset))
	until(t, "preset", time.Second, func() bool { return len(cam.list()) == n+2 })
	w.studio.Lost()
	time.Sleep(150 * time.Millisecond)
	if g := cam.list(); len(g) != n+2 {
		t.Fatalf("the preset was stopped: %v", g)
	}
}

func TestStopOverTCP(t *testing.T) {
	w := newWire(t, 0)
	ln, err := net.Listen("tcp4", camIP+":5678")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 10)
	go func() {
		k, err := ln.Accept()
		if err != nil {
			return
		}
		b := make([]byte, 100)
		for {
			n, err := k.Read(b)
			if err != nil {
				return
			}
			got <- fmt.Sprintf("%x", b[:n])
		}
	}()
	c, err := net.Dial("tcp4", roomIP+":5678")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, left)
	<-got
	w.set(true)
	select {
	case g := <-got:
		if g != ownHalt {
			t.Fatal(g)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no stop")
	}
	w.set(false)
}

// A big web page comes complete, several at once, and drive commands do not wait behind them.
func TestWebPage(t *testing.T) {
	w := newWire(t, 25*time.Millisecond)
	cam := newCamera(t, 52381)
	page := bytes.Repeat([]byte("0123456789abcdef"), 20000) // 320 kB
	ln, err := net.Listen("tcp4", camIP+":80")
	if err != nil {
		t.Skip("port 80 is taken: ", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			n, _ := io.Copy(io.Discard, r.Body)
			fmt.Fprint(rw, n)
			return
		}
		rw.Write(page)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	var wg sync.WaitGroup
	at := time.Now()
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := http.Get("http://" + roomIP + "/")
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if err != nil || !bytes.Equal(b, page) {
				t.Errorf("%d bytes, %v", len(b), err)
			}
		}()
	}
	c := dialRoom(t, 52381)
	var worst time.Duration
	for i := range 15 {
		began := time.Now()
		c.Write(headed(uint32(i), preset))
		answer(t, c)
		worst = max(worst, time.Since(began))
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()
	t.Logf("960 kB in %v, slowest answer to a command %v, %d commands", time.Since(at), worst, len(cam.list()))
	if worst > 250*time.Millisecond {
		t.Errorf("a command waited %v behind the web page", worst)
	}
	res, err := http.Post("http://"+roomIP+"/", "text/plain", strings.NewReader(strings.Repeat("x", 100000)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != "100000" {
		t.Fatalf("upload: %s", b)
	}
	http.DefaultClient.CloseIdleConnections()
	until(t, "all connections ended", 2*time.Second, func() bool {
		return len(w.studio.st.all(nil)) == 0 && len(w.control.st.all(nil)) == 0
	})
	until(t, "nothing under way", time.Second, func() bool { return len(w.studio.st.slots) == 0 && len(w.control.st.slots) == 0 })
	if w.most > 60 {
		t.Errorf("queue reached %d of 64", w.most)
	}
}

// Nothing listens at the camera, or the studio has no camera: the browser is told at once, and other ports are shut.
func TestNoCamera(t *testing.T) {
	w := newWire(t, 0)
	w.studio.Set([Cameras]string{})
	c, err := net.Dial("tcp4", roomIP+":8080")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("connection stays open: %v", err)
	}
	// A control room that names a port which is not in the list gets nothing.
	w.studio.Set([Cameras]string{camIP})
	ln, err := net.Listen("tcp4", camIP+":5960")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hit := make(chan bool, 1)
	go func() {
		if k, err := ln.Accept(); err == nil {
			k.Close()
			hit <- true
		}
	}()
	w.studio.Receive(open, 0, binary.BigEndian.AppendUint16(id4(99, nil), 5960), 0)
	select {
	case <-hit:
		t.Fatal("NDI port reached")
	case <-time.After(300 * time.Millisecond):
	}
}

// Both sides forget everything when the other one starts anew.
func TestRestart(t *testing.T) {
	w := newWire(t, 0)
	ln, err := net.Listen("tcp4", camIP+":8080")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			k, err := ln.Accept()
			if err != nil {
				return
			}
			go io.Copy(k, k)
		}
	}()
	c, err := net.Dial("tcp4", roomIP+":8080")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "hello")
	b := make([]byte, 5)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "hello" {
		t.Fatal(string(b), err)
	}
	w.control.Receive(ask, 0, nil)
	w.studio.Receive(ask, 0, nil, 0)
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(b); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("still open: %v", err)
	}
	if len(w.studio.st.all(nil)) != 0 || len(w.studio.st.slots) != 0 {
		t.Fatal("the studio kept a connection")
	}
}

func TestCheckCamera(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "0.0.0.0", "255.255.255.255", "224.0.0.1", "camera", "::1", "1.2.3"} {
		if _, err := CheckCamera(s); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	if a, err := CheckCamera(" 192.168.100.100 "); a != "192.168.100.100" || err != nil {
		t.Error(a, err)
	}
}
