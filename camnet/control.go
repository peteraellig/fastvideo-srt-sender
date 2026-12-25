package camnet

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"
)

// CamStatus is one camera as the control room sees it.
type CamStatus struct {
	Addr    string   `json:"addr"`        // its address in the control room, "" = none
	Ready   bool     `json:"ready"`       // VISCA on port 52381 is open there
	Closed  []string `json:"closed"`      // ports that could not be opened, for example "tcp 80"
	Error   string   `json:"error"`       // why the first of them could not
	SentAgo int64    `json:"sent_ago_ms"` // last VISCA packet of a controller, -1 = none yet
	BackAgo int64    `json:"back_ago_ms"` // last VISCA answer of the camera, -1 = none yet
	Open    int      `json:"open"`        // TCP connections at the moment
}

type ControlStatus struct {
	Cams   [Cameras]CamStatus `json:"cams"`
	Studio *Info              `json:"studio"` // nil = the studio has not told anything lately
}

type door struct {
	Port
	cam    byte
	addr   string
	err    error
	tcp    net.Listener
	udp    net.PacketConn
	closed bool
}

type client struct {
	d    *door
	addr net.Addr
	last time.Time
}

// Control is the side of mixer, control desk and browser.
type Control struct {
	o  Options
	st *streams

	mu      sync.Mutex
	addr    [Cameras]string
	doors   []*door
	nextID  uint32
	clients map[uint32]*client
	ids     map[string]uint32 // door and address of the client
	sent    [Cameras]time.Time
	back    [Cameras]time.Time
	studio  Info
	told    time.Time

	quit chan struct{}
	wg   sync.WaitGroup
}

func NewControl(o Options) *Control {
	c := &Control{o: o, st: newStreams(o), clients: map[uint32]*client{}, ids: map[string]uint32{}, quit: make(chan struct{})}
	var b [4]byte
	rand.Read(b[:])
	c.nextID = binary.BigEndian.Uint32(b[:])
	c.wg.Add(1)
	go c.beat()
	return c
}

func (c *Control) Close() {
	close(c.quit)
	c.wg.Wait()
	c.Set([Cameras]string{})
	c.st.reset(nil)
}

// Set opens the ports on these addresses; "" = none. An address Windows does not have (yet) is tried again.
func (c *Control) Set(addr [Cameras]string) {
	c.mu.Lock()
	var keep []*door
	var changed [Cameras]bool
	for i := range addr {
		changed[i] = addr[i] != c.addr[i]
	}
	for _, d := range c.doors {
		if changed[d.cam] {
			d.shut()
		} else {
			keep = append(keep, d)
		}
	}
	for id, k := range c.clients {
		if changed[k.d.cam] {
			c.forget(id)
		}
	}
	for i, a := range addr {
		if changed[i] {
			c.sent[i], c.back[i] = time.Time{}, time.Time{}
			if a != "" {
				for _, p := range Ports {
					keep = append(keep, &door{Port: p, cam: byte(i), addr: a})
				}
			}
		}
	}
	c.doors, c.addr = keep, addr
	c.openDoors()
	c.mu.Unlock()
	for _, s := range c.st.all(func(s *stream) bool { return changed[s.cam] }) {
		c.st.close(s, true)
	}
}

func (d *door) shut() {
	d.closed = true
	if d.tcp != nil {
		d.tcp.Close()
	}
	if d.udp != nil {
		d.udp.Close()
	}
}

// openDoors tries every port that is not open; call with mu held.
func (c *Control) openDoors() {
	for _, d := range c.doors {
		if d.tcp != nil || d.udp != nil {
			continue
		}
		at := net.JoinHostPort(d.addr, fmt.Sprint(d.Port.Port))
		if d.Net == "udp" {
			if d.udp, d.err = net.ListenPacket("udp4", at); d.err != nil {
				d.udp = nil
				continue
			}
			go c.readUDP(d, d.udp)
		} else {
			if d.tcp, d.err = net.Listen("tcp4", at); d.err != nil {
				d.tcp = nil
				continue
			}
			go c.accept(d, d.tcp)
		}
	}
}

func (c *Control) beat() {
	defer c.wg.Done()
	t := time.NewTicker(aliveEvery)
	defer t.Stop()
	for n := 0; ; n++ {
		c.o.Send(alive, 0, nil)
		if n%10 == 0 {
			c.mu.Lock()
			c.openDoors()
			c.mu.Unlock()
		}
		select {
		case <-c.quit:
			return
		case <-t.C:
		}
	}
}

func (c *Control) accept(d *door, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		c.mu.Lock()
		c.nextID++
		id := c.nextID
		c.mu.Unlock()
		s := c.st.add(id, d.cam, nil)
		if !c.o.Send(open, d.cam, binary.BigEndian.AppendUint16(id4(id, nil), uint16(d.Port.Port))) {
			c.st.close(s, false) // no connection to the studio
			conn.Close()
			continue
		}
		go c.st.run(s, conn)
	}
}

func (c *Control) readUDP(d *door, conn net.PacketConn) {
	buf := make([]byte, chunk)
	for {
		n, from, err := conn.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // Windows: an earlier answer did not reach the client
			time.Sleep(time.Millisecond)
			continue
		}
		key := fmt.Sprint(d.cam, " ", d.Port.Port, " ", from)
		c.mu.Lock()
		if d.closed {
			c.mu.Unlock()
			return
		}
		id, known := c.ids[key]
		if !known {
			if len(c.clients) >= maxFlows {
				c.forgetOldest()
			}
			c.nextID++
			id = c.nextID
			c.ids[key] = id
			c.clients[id] = &client{d: d, addr: from}
		}
		c.clients[id].last = time.Now()
		if d.Visca {
			c.sent[d.cam] = time.Now()
		}
		c.mu.Unlock()
		c.o.Send(packet, d.cam, append(binary.BigEndian.AppendUint16(id4(id, nil), uint16(d.Port.Port)), buf[:n]...))
	}
}

// forget and forgetOldest: call with mu held.
func (c *Control) forget(id uint32) {
	delete(c.clients, id)
	for k, v := range c.ids {
		if v == id {
			delete(c.ids, k)
		}
	}
}

func (c *Control) forgetOldest() {
	var id uint32
	var at time.Time
	for i, k := range c.clients {
		if at.IsZero() || k.last.Before(at) {
			id, at = i, k.last
		}
	}
	c.forget(id)
}

// Lost: the connection to the bridge has ended.
func (c *Control) Lost() {
	c.st.reset(nil)
	c.mu.Lock()
	c.told = time.Time{}
	c.mu.Unlock()
}

// Receive takes a frame of the studio.
func (c *Control) Receive(typ, cam byte, b []byte) {
	if cam >= Cameras {
		return
	}
	switch typ {
	case ask: // the studio has just started
		c.st.reset(nil)
	case info:
		var in Info
		if json.Unmarshal(b, &in) == nil {
			c.mu.Lock()
			c.studio, c.told = in, time.Now()
			c.mu.Unlock()
		}
	case data, taken, end:
		if len(b) >= 4 {
			c.st.receive(typ, cam, binary.BigEndian.Uint32(b), b[4:])
		}
	case packet:
		if len(b) < 6 {
			return
		}
		c.mu.Lock()
		k := c.clients[binary.BigEndian.Uint32(b)]
		if k != nil && k.d.Visca {
			c.back[k.d.cam] = time.Now()
		}
		c.mu.Unlock()
		if k != nil {
			k.d.udp.WriteTo(b[6:], k.addr)
		}
	}
}

func (c *Control) Status() ControlStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := ControlStatus{}
	ago := func(t time.Time) int64 {
		if t.IsZero() {
			return -1
		}
		return time.Since(t).Milliseconds()
	}
	for i := range st.Cams {
		st.Cams[i] = CamStatus{Addr: c.addr[i], Closed: []string{}, SentAgo: ago(c.sent[i]), BackAgo: ago(c.back[i])}
	}
	for _, d := range c.doors {
		k := &st.Cams[d.cam]
		switch {
		case d.err != nil:
			if k.Error == "" {
				k.Error = d.err.Error()
			}
			k.Closed = append(k.Closed, fmt.Sprintf("%s %d", d.Net, d.Port.Port))
		case d.Net == "udp" && d.Port.Port == 52381:
			k.Ready = true
		}
	}
	for _, s := range c.st.all(nil) {
		st.Cams[s.cam].Open++
	}
	if time.Since(c.told) < 3*time.Second {
		in := c.studio
		st.Studio = &in
	}
	return st
}

// IsLoopback tells whether the address only exists on this PC.
func IsLoopback(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && ip.IsLoopback()
}
