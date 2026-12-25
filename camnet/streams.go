// Package camnet carries the network of the cameras (PTZ) between the control room (FastVideo Receiver) and the studio
// (FastVideo Sender) over the channel "lan" of the data channel of SRT Bridge. This package is the same in receiver
// and sender.
//
// Control room: every camera has an address of its own on the receiver PC. Whatever a mixer, a control desk or a
// browser sends to the ports in the list Ports of this address comes out in the studio at the real camera, and the
// answers come back. Nothing else passes: not the picture (NDI) and no other device of the studio.
//
// Studio: the camera is only reached at the address entered there; the control room cannot name another one.
//
// Safety stop: with VISCA "drive" means "drive until stop". The control room says five times a second that it is there.
// When that is missing for aliveLimit, the studio stops every camera that is being driven. Drive commands that were
// under way for too long are thrown away, stop commands never.
package camnet

import (
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Frame types of the data channel, payload integers big-endian.
const (
	ask    = 4  // the other side has just connected (datalink.Ask)
	alive  = 30 // control room -> studio, every aliveEvery
	open   = 31 // control room -> studio, new TCP connection: id u32 | port u16
	data   = 32 // both ways: id u32 | bytes
	taken  = 33 // both ways: id u32; one data frame has been handed on, the next may come
	end    = 34 // both ways: id u32; the connection is over
	packet = 35 // both ways, UDP: flow u32 | port u16 | bytes
	info   = 36 // studio -> control room, once a second: JSON Info
)

// Cameras is the number of cameras a frame can name.
const Cameras = 4

const (
	aliveEvery = 200 * time.Millisecond
	aliveLimit = time.Second
	driveAge   = 700 * time.Millisecond // an older drive command is thrown away

	chunk      = 2048
	perStream  = 8         // data frames of one connection under way
	underWay   = 32        // of all together, so that a web page never fills the line in front of a drive command
	bytesPerS  = 400 << 10 // and never takes much of the line of the pictures
	maxStreams = 48
	maxFlows   = 64
	flowIdle   = 5 * time.Minute
	writeLimit = 10 * time.Second
	dialLimit  = 4 * time.Second
)

// Port is one that passes.
type Port struct {
	Net   string `json:"net"` // "udp" or "tcp"
	Port  int    `json:"port"`
	Visca bool   `json:"visca"`
}

// Ports that pass, the same for every camera.
var Ports = []Port{
	{"udp", 52381, true}, {"udp", 1259, true}, {"tcp", 52381, true}, {"tcp", 5678, true}, // VISCA over IP
	{"tcp", 80, false}, {"tcp", 443, false}, {"tcp", 8080, false}, // web page, and the interface of BirdDog
}

func portOf(network string, port int) (Port, bool) {
	for _, p := range Ports {
		if p.Net == network && p.Port == port {
			return p, true
		}
	}
	return Port{}, false
}

// Options of both sides.
type Options struct {
	// Send queues a frame of the data channel; false = not possible at the moment. Must not wait.
	Send func(typ, camera byte, payload []byte) bool
	// Event tells what is worth a line in the log.
	Event func(string)
}

// stream is one TCP connection through the tunnel.
type stream struct {
	id    uint32
	cam   byte
	in    chan []byte // from the other side; nil = the other side has ended it
	may   chan struct{}
	quit  chan struct{}
	once  sync.Once
	last  atomic.Int64 // Unix ms
	out   int          // data frames under way, with streams.mu
	conn  net.Conn     // with streams.mu; nil while the studio is still connecting
	visca *visca       // studio only
}

func (s *stream) touch() { s.last.Store(time.Now().UnixMilli()) }

// streams are all of them on one side.
type streams struct {
	o     Options
	slots chan struct{}

	mu   sync.Mutex
	list map[uint32]*stream

	paceMu sync.Mutex
	paceAt time.Time
}

func newStreams(o Options) *streams {
	return &streams{o: o, list: map[uint32]*stream{}, slots: make(chan struct{}, underWay)}
}

func (m *streams) add(id uint32, cam byte, v *visca) *stream {
	s := &stream{id: id, cam: cam, visca: v, in: make(chan []byte, perStream+2), may: make(chan struct{}, perStream), quit: make(chan struct{})}
	s.touch()
	m.mu.Lock()
	old := m.list[id]
	if old == nil && len(m.list) >= maxStreams {
		for _, o := range m.list { // the one that rested longest makes room
			if old == nil || o.last.Load() < old.last.Load() {
				old = o
			}
		}
	}
	m.mu.Unlock()
	if old != nil {
		m.close(old, true)
	}
	m.mu.Lock()
	m.list[id] = s
	m.mu.Unlock()
	return s
}

func (m *streams) get(id uint32) *stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list[id]
}

func (m *streams) all(match func(*stream) bool) []*stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	var l []*stream
	for _, s := range m.list {
		if match == nil || match(s) {
			l = append(l, s)
		}
	}
	return l
}

// close ends a connection here, and on the other side if tell.
func (m *streams) close(s *stream, tell bool) {
	s.once.Do(func() {
		close(s.quit)
		m.mu.Lock()
		if m.list[s.id] == s {
			delete(m.list, s.id)
		}
		back, conn := s.out, s.conn
		s.out = 0
		m.mu.Unlock()
		for ; back > 0; back-- {
			<-m.slots
		}
		if conn != nil {
			conn.Close()
		}
		if tell {
			go func() {
				for i := 0; i < 100 && !m.o.Send(end, s.cam, id4(s.id, nil)); i++ {
					time.Sleep(10 * time.Millisecond)
				}
			}()
		}
	})
}

// reset ends all; the other side is gone or new and knows none of them.
func (m *streams) reset(match func(*stream) bool) {
	for _, s := range m.all(match) {
		m.close(s, false)
	}
}

func id4(id uint32, b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(b)), id), b...)
}

// send waits until the frame is queued; false = the connection has ended meanwhile.
func (m *streams) send(s *stream, typ byte, b []byte) bool {
	p := id4(s.id, b)
	for !m.o.Send(typ, s.cam, p) {
		select {
		case <-s.quit:
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
	return true
}

func (m *streams) pace(s *stream, n int) {
	m.paceMu.Lock()
	now := time.Now()
	if m.paceAt.Before(now.Add(-50 * time.Millisecond)) {
		m.paceAt = now.Add(-50 * time.Millisecond)
	}
	m.paceAt = m.paceAt.Add(time.Duration(n) * time.Second / bytesPerS)
	wait := m.paceAt.Sub(now)
	m.paceMu.Unlock()
	if wait > 0 {
		select {
		case <-s.quit:
		case <-time.After(wait):
		}
	}
}

// run connects the stream with a local connection until one side ends.
func (m *streams) run(s *stream, conn net.Conn) {
	m.mu.Lock()
	gone := m.list[s.id] != s
	if !gone {
		s.conn = conn
	}
	m.mu.Unlock()
	if gone {
		conn.Close()
		return
	}
	go m.writeLoop(s, conn)
	buf := make([]byte, chunk)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			s.touch()
			select {
			case s.may <- struct{}{}:
			case <-s.quit:
				return
			}
			select {
			case m.slots <- struct{}{}:
			case <-s.quit:
				return
			}
			m.mu.Lock()
			gone := m.list[s.id] != s
			if !gone {
				s.out++
			}
			m.mu.Unlock()
			if gone {
				<-m.slots
				return
			}
			m.pace(s, n)
			if !m.send(s, data, buf[:n]) {
				return
			}
		}
		if err != nil {
			m.close(s, true) // what was read is queued before the end
			return
		}
	}
}

func (m *streams) writeLoop(s *stream, conn net.Conn) {
	for {
		select {
		case <-s.quit:
			return
		case b := <-s.in:
			if b == nil {
				m.close(s, false)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(writeLimit))
			if _, err := conn.Write(b); err != nil {
				m.close(s, true)
				return
			}
			if !m.send(s, taken, nil) {
				return
			}
		}
	}
}

// receive takes data, taken and end from the other side; it never waits.
func (m *streams) receive(typ, cam byte, id uint32, b []byte) {
	s := m.get(id)
	if s == nil {
		if typ == data {
			m.o.Send(end, cam, id4(id, nil)) // unknown here: the other side shall end it too
		}
		return
	}
	s.touch()
	switch typ {
	case data:
		if b == nil {
			b = []byte{}
		}
	case end:
		b = nil
	case taken:
		m.mu.Lock()
		ok := s.out > 0
		if ok {
			s.out--
		}
		m.mu.Unlock()
		if ok {
			<-m.slots
			<-s.may
		}
		return
	}
	select {
	case s.in <- b:
	default:
		m.close(s, true) // more than was allowed
	}
}
