package camnet

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Info is what the studio tells the control room.
type Info struct {
	Cams [Cameras]CamInfo `json:"cams"`
}

type CamInfo struct {
	Addr    string `json:"addr"`    // in the studio, "" = no camera entered
	Here    bool   `json:"here"`    // it answers there
	Looked  bool   `json:"looked"`  // false = not known yet
	Moving  bool   `json:"moving"`  // being driven by VISCA
	Stopped int    `json:"stopped"` // safety stops since the start
}

// CheckCamera makes the address of a camera in the studio fit, or says what is wrong.
func CheckCamera(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() {
		return "", errors.New("the address of the camera is an IPv4 address, for example 192.168.1.80")
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return "", errors.New("this is not the address of a camera")
	}
	return ip.String(), nil
}

// flow is one UDP sender of the control room and its own socket towards the camera.
type flow struct {
	cam   byte
	port  int
	conn  net.Conn
	last  time.Time
	count uint64 // packets of the controller
	visca *visca // nil on other ports
}

// Studio is the side of the cameras.
type Studio struct {
	o  Options
	st *streams

	mu    sync.Mutex
	cams  [Cameras]CamInfo
	flows map[uint32]*flow
	heard time.Time // last sign of the control room
	there bool      // it is there; false = everything has been stopped

	quit chan struct{}
	wg   sync.WaitGroup
}

func NewStudio(o Options) *Studio {
	s := &Studio{o: o, st: newStreams(o), flows: map[uint32]*flow{}, quit: make(chan struct{})}
	s.wg.Add(2)
	go s.watch()
	go s.lookLoop()
	return s
}

// Close stops driven cameras and ends everything.
func (s *Studio) Close() {
	close(s.quit)
	s.wg.Wait()
	s.halt("camera control ends")
	time.Sleep(60 * time.Millisecond)
	s.closeAll(func(byte) bool { return true })
}

// Set takes over the camera addresses (already checked). A camera whose address changes is stopped at the old one.
func (s *Studio) Set(addr [Cameras]string) {
	s.mu.Lock()
	var changed [Cameras]bool
	for i, a := range addr {
		changed[i] = s.cams[i].Addr != a
	}
	s.mu.Unlock()
	hit := func(cam byte) bool { return int(cam) < Cameras && changed[cam] }
	s.haltThese("other camera address", hit)
	s.closeAll(hit)
	s.mu.Lock()
	for i, a := range addr {
		if changed[i] {
			s.cams[i] = CamInfo{Addr: a}
		}
	}
	s.mu.Unlock()
}

// Lost: the connection to the bridge has ended.
func (s *Studio) Lost() {
	s.halt("connection lost")
	s.st.reset(nil)
}

func (s *Studio) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := Info{Cams: s.cams}
	for _, f := range s.flows {
		if f.visca != nil && f.visca.moving() {
			in.Cams[f.cam].Moving = true
		}
	}
	return in
}

// Receive takes a frame of the control room; it never waits for the network.
func (s *Studio) Receive(typ, cam byte, b []byte, age time.Duration) {
	if cam >= Cameras {
		return
	}
	switch typ {
	case ask: // the control room has just started
		s.halt("control room connected anew")
		s.st.reset(nil)
	case alive:
		s.mu.Lock()
		s.heard, s.there = time.Now(), true
		s.mu.Unlock()
	case open:
		if len(b) == 6 {
			s.open(cam, binary.BigEndian.Uint32(b), int(binary.BigEndian.Uint16(b[4:])))
		}
	case data:
		if len(b) < 4 {
			return
		}
		id, p := binary.BigEndian.Uint32(b), b[4:]
		if t := s.st.get(id); t != nil && t.visca != nil {
			s.mu.Lock()
			next, starts := t.visca.look(first(viscaSplit(p)))
			if starts && age > driveAge {
				p = []byte{}
			} else {
				t.visca.drives = next
			}
			s.mu.Unlock()
		}
		s.st.receive(typ, cam, id, p)
	case taken, end:
		if len(b) == 4 {
			s.st.receive(typ, cam, binary.BigEndian.Uint32(b), nil)
		}
	case packet:
		if len(b) >= 6 {
			s.packet(cam, binary.BigEndian.Uint32(b), int(binary.BigEndian.Uint16(b[4:])), b[6:], age)
		}
	}
}

func first(b []byte, _ bool) []byte { return b }

func (s *Studio) addr(cam byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cams[cam].Addr
}

func (s *Studio) open(cam byte, id uint32, port int) {
	p, ok := portOf("tcp", port)
	addr := s.addr(cam)
	if !ok || addr == "" {
		s.o.Send(end, cam, id4(id, nil))
		return
	}
	var v *visca
	if p.Visca {
		v = &visca{addr: 0x81}
	}
	t := s.st.add(id, cam, v)
	go func() {
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort(addr, fmt.Sprint(port)), dialLimit)
		if err != nil {
			s.st.close(t, true)
			return
		}
		s.st.run(t, conn)
	}()
}

func (s *Studio) packet(cam byte, id uint32, port int, b []byte, age time.Duration) {
	p, ok := portOf("udp", port)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flows[id]
	if f != nil && (f.cam != cam || f.port != port) {
		f.conn.Close() // the number belongs to somebody else now
		delete(s.flows, id)
		f = nil
	}
	if f == nil {
		if s.cams[cam].Addr == "" {
			return
		}
		s.makeRoom()
		conn, err := net.Dial("udp4", net.JoinHostPort(s.cams[cam].Addr, fmt.Sprint(port))) // UDP: does not wait
		if err != nil {
			return
		}
		f = &flow{cam: cam, port: port, conn: conn}
		if p.Visca {
			f.visca = &visca{addr: 0x81}
		}
		s.flows[id] = f
		go s.answers(id, f)
	}
	f.last = time.Now()
	f.count++
	if f.visca != nil {
		if b = f.visca.toCamera(b, age > driveAge); b == nil {
			return
		}
	}
	f.conn.Write(b)
}

// makeRoom removes flows nobody uses; call with mu held.
func (s *Studio) makeRoom() {
	var oldest uint32
	var at time.Time
	for id, f := range s.flows {
		if time.Since(f.last) > flowIdle {
			f.conn.Close()
			delete(s.flows, id)
		} else if at.IsZero() || f.last.Before(at) {
			oldest, at = id, f.last
		}
	}
	if len(s.flows) >= maxFlows {
		s.flows[oldest].conn.Close()
		delete(s.flows, oldest)
	}
}

func (s *Studio) answers(id uint32, f *flow) {
	buf := make([]byte, chunk)
	for {
		n, err := f.conn.Read(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // Windows reports here that nobody listens at the camera
			select {
			case <-s.quit:
				return
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		b := buf[:n]
		s.mu.Lock()
		s.cams[f.cam].Here, s.cams[f.cam].Looked = true, true
		if f.visca != nil {
			b = f.visca.fromCamera(b)
		}
		s.mu.Unlock()
		if b != nil {
			s.o.Send(packet, f.cam, append(binary.BigEndian.AppendUint16(id4(id, nil), uint16(f.port)), b...))
		}
	}
}

// ---- safety stop ----

func (s *Studio) watch() {
	defer s.wg.Done()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for n := 0; ; n++ {
		select {
		case <-s.quit:
			return
		case <-t.C:
		}
		s.mu.Lock()
		gone := s.there && time.Since(s.heard) > aliveLimit
		if gone {
			s.there = false
		}
		s.mu.Unlock()
		if gone {
			s.halt("nothing comes from the control room")
		}
		if n%20 == 0 {
			b, _ := json.Marshal(s.Info())
			s.o.Send(info, 0, b)
		}
	}
}

func (s *Studio) halt(why string) { s.haltThese(why, func(byte) bool { return true }) }

// haltThese stops what is being driven. UDP can lose a packet, so the stop goes out three times, unless a new
// command has come meanwhile.
func (s *Studio) haltThese(why string, match func(cam byte) bool) {
	var hit [Cameras]bool
	s.mu.Lock()
	for _, f := range s.flows {
		if f.visca == nil || !f.visca.moving() || !match(f.cam) {
			continue
		}
		drives, count := f.visca.drives, f.count
		f.visca.drives = [3]bool{}
		hit[f.cam] = true
		for _, b := range f.visca.stop(drives) {
			f.conn.Write(b)
		}
		go func() {
			for range 2 {
				time.Sleep(25 * time.Millisecond)
				s.mu.Lock()
				if f.count == count {
					for _, b := range f.visca.stop(drives) {
						f.conn.Write(b)
					}
				}
				s.mu.Unlock()
			}
		}()
	}
	for _, t := range s.st.all(func(t *stream) bool { return t.visca != nil && match(t.cam) }) {
		if !t.visca.moving() {
			continue
		}
		drives := t.visca.drives
		t.visca.drives = [3]bool{}
		hit[t.cam] = true
		s.st.mu.Lock()
		conn := t.conn
		s.st.mu.Unlock()
		if conn != nil {
			for _, b := range t.visca.stop(drives) {
				conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
				conn.Write(b)
			}
		}
	}
	for i := range hit {
		if hit[i] {
			s.cams[i].Stopped++
		}
	}
	s.mu.Unlock()
	for i := range hit {
		if hit[i] {
			s.o.Event(fmt.Sprintf("Camera %d stopped: %s", i+1, why))
		}
	}
}

func (s *Studio) closeAll(match func(cam byte) bool) {
	s.st.reset(func(t *stream) bool { return match(t.cam) })
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, f := range s.flows {
		if match(f.cam) {
			f.conn.Close()
			delete(s.flows, id)
		}
	}
}

// ---- is the camera there ----

// lookLoop knocks at the web page of the camera. A refusal counts too: somebody is there.
func (s *Studio) lookLoop() {
	defer s.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var at [Cameras]time.Time
	var was [Cameras]string
	for {
		for i := range Cameras {
			a := s.addr(byte(i))
			if a == "" || (a == was[i] && time.Since(at[i]) < 5*time.Second) {
				was[i] = a
				continue
			}
			at[i], was[i] = time.Now(), a
			go func() {
				conn, err := net.DialTimeout("tcp4", net.JoinHostPort(a, "80"), 2*time.Second)
				if err == nil {
					conn.Close()
				}
				here := err == nil || refused(err)
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.cams[i].Addr != a {
					return
				}
				for _, f := range s.flows { // a camera without web page
					here = here || (int(f.cam) == i && f.visca != nil && s.cams[i].Here && time.Since(f.last) < 10*time.Second)
				}
				s.cams[i].Here, s.cams[i].Looked = here, true
			}()
		}
		select {
		case <-s.quit:
			return
		case <-t.C:
		}
	}
}

func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.Errno(10061))
}
