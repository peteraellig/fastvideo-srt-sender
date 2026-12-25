// Package talkback is the sound of the talkback between the control room (FastVideo Receiver) and the studio (FastVideo
// Sender): one sound device on each side, two channels there and two back, as Opus over the data channel of SRT Bridge.
// It is the same in receiver and sender; talk.go connects it with package datalink.
//
// Out: device -> low cut -> volume -> limiter -> Opus, 20 ms per packet -> send.
// In:  packet -> Opus -> buffer (jitter) of its sender -> gate -> all senders together -> volume -> limiter -> device.
//
// Payload of a packet: flags u8 | number u16 big-endian | Opus. flagEnd (without sound) says that the sender has
// stopped on purpose.
package talkback

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"sync"
	"time"
)

const (
	flagEnd    = 1
	headerSize = 3
	// MaxAge: a packet that was under way for longer than this beyond the fastest one is of no use any more.
	MaxAge = 300 * time.Millisecond
)

// Config is saved in talkback.json.
type Config struct {
	In        Device  `json:"in"`  // microphone or line in; no ID and no name = none
	Out       Device  `json:"out"` // headphones or line out
	Channels  string  `json:"channels"`
	InDB      float64 `json:"in_db"`
	OutDB     float64 `json:"out_db"`
	Muted     bool    `json:"muted"`
	ListenOff bool    `json:"listen_off"` // nothing is played; the volume stays
	Off       bool    `json:"off"`        // switched off as a whole (sender, General setup): no device is opened
	GateDB    float64 `json:"gate_db"`    // for what comes in; -90 = off
	Kbps      int     `json:"kbps"`
}

// None: no device is chosen.
func (d Device) None() bool { return d.ID == "" && d.Name == "" }

func (c *Config) validate() error {
	switch c.Channels {
	case "lr", "1", "2":
	default:
		return errors.New("unknown choice of channels")
	}
	for _, db := range []float64{c.InDB, c.OutDB} {
		if !(db >= -40 && db <= 20) {
			return errors.New("the volume is -40 to +20 dB")
		}
	}
	if !(c.GateDB >= gateOff && c.GateDB <= -10) {
		return errors.New("the gate is -90 (off) to -10 dB")
	}
	if c.Kbps < 32 || c.Kbps > 128 {
		return errors.New("the bitrate is 32 to 128 kbit/s")
	}
	if len(c.In.ID)+len(c.In.Name)+len(c.Out.ID)+len(c.Out.Name) > 4096 {
		return errors.New("unknown device")
	}
	return nil
}

// Options connect the engine with the program around it.
type Options struct {
	Path   string                     // of talkback.json
	Gate   bool                       // the control room has the gate, the studio does not
	Write  func(string, []byte) error // saves a file safely
	Switch bool                       // there is a switch for the whole talkback (Config.Off); it is off until it was set up
	Send   func(payload []byte) bool  // to the other side; must not wait
	Ready  func() bool                // somebody is there to hear it
}

// Side is what the interface shows of one device.
type Side struct {
	State  string     `json:"state"` // "off", "on", "error"
	Error  string     `json:"error"`
	Levels [2]float64 `json:"levels"` // dBFS, -100 = nothing
}

type Status struct {
	Config   Config  `json:"config"`
	Gate     bool    `json:"has_gate"`
	In       Side    `json:"in"`
	Out      Side    `json:"out"`
	Sending  bool    `json:"sending"`
	Talking  bool    `json:"receiving"` // sound comes from the other side
	Open     [2]bool `json:"gate_open"`
	BufferMS int     `json:"buffer_ms"`
	Empty    uint64  `json:"empty"`   // the buffer ran empty: a short gap
	Skipped  uint64  `json:"skipped"` // too much had piled up: a jump
}

type source struct {
	dec    *decoder
	buf    *jitter
	gate   gate
	number uint16
	at     time.Time
}

const sourceGone = 2 * time.Second

type Engine struct {
	o Options

	apply    sync.Mutex // one change of the settings at a time
	stopIn   func()
	stopOut  func()
	stopTest func()

	mu        sync.Mutex
	cfg       Config
	in        Side
	out       Side
	inM       meter
	outM      meter
	sent      time.Time
	micTimer  *time.Timer // closes the microphone when nobody else does
	saveTimer *time.Timer

	saving sync.Mutex // one writer of the file at a time

	// Playback, taken by the thread of the output device every 10 ms and by the reading goroutine of the line.
	play           sync.Mutex
	sources        map[byte]*source
	test           []float32
	outLimit       limiter
	mix            []float32
	empty, skipped uint64 // of senders that are gone

	// Only used by the thread of the input device.
	cut     lowCut
	inLimit limiter
	frame   []float32
	number  uint16
	talking bool
	inGain  float32
}

func New(o Options) *Engine {
	e := &Engine{o: o, sources: map[byte]*source{}, in: Side{State: "off"}, out: Side{State: "off"}}
	e.cfg = Config{Channels: "lr", GateDB: gateOff, Kbps: 64, Off: o.Switch}
	if o.Gate {
		e.cfg.GateDB = -50
	}
	b, err := os.ReadFile(o.Path)
	if errors.Is(err, os.ErrNotExist) {
		return e
	}
	cfg := e.cfg
	if err == nil {
		b := bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
		var has struct {
			Off *bool `json:"off"`
		}
		err = json.Unmarshal(b, &cfg)
		if !o.Switch {
			cfg.Off = false
		} else if err == nil && json.Unmarshal(b, &has) == nil && has.Off == nil {
			cfg.Off = cfg.In.None() && cfg.Out.None() // stored before there was a switch
		}
	}
	if err == nil {
		err = cfg.validate()
	}
	if err != nil {
		log.Printf("talkback: %s could not be used, starting without devices: %v", o.Path, err)
		os.WriteFile(o.Path+".damaged", b, 0o600)
		return e
	}
	e.cfg = cfg
	return e
}

func (e *Engine) Config() Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// Active: a device is chosen and not switched off, so the connection for sound is needed.
func (e *Engine) Active() bool {
	c := e.Config()
	return !c.Off && (!c.In.None() || !c.Out.None())
}

func (e *Engine) Start() {
	e.apply.Lock()
	defer e.apply.Unlock()
	c := e.Config()
	e.startIn(c)
	e.startOut(c)
}

func (e *Engine) Stop() {
	e.apply.Lock()
	defer e.apply.Unlock()
	e.halt(&e.stopIn)
	e.halt(&e.stopOut)
	e.Reset()
	e.mu.Lock()
	if e.micTimer != nil { // a button is being held: never start again with an open microphone
		e.stopMicTimer()
		e.cfg.Muted = true
	}
	open := e.saveTimer != nil && e.saveTimer.Stop()
	e.mu.Unlock()
	if open {
		e.save()
	}
}

func (e *Engine) halt(stop *func()) {
	if *stop != nil {
		(*stop)()
		*stop = nil
	}
}

// Update changes the settings and saves them. A device is only opened anew when it is another one; everything else
// works at once.
func (e *Engine) Update(change func(*Config)) error {
	e.apply.Lock()
	defer e.apply.Unlock()
	e.mu.Lock()
	old, next := e.cfg, e.cfg
	change(&next)
	if err := next.validate(); err != nil {
		e.mu.Unlock()
		return err
	}
	e.cfg = next
	if next.Muted != old.Muted {
		e.stopMicTimer()
	}
	e.mu.Unlock()
	err := e.save()
	if next.In != old.In || next.Off != old.Off || next.Kbps != old.Kbps {
		e.halt(&e.stopIn)
		e.startIn(next)
	}
	if next.Out != old.Out || next.Off != old.Off {
		e.halt(&e.stopOut)
		e.startOut(next)
	}
	return err
}

func (e *Engine) save() error {
	e.saving.Lock()
	defer e.saving.Unlock()
	e.mu.Lock()
	c := e.cfg
	c.Muted = c.Muted || e.micTimer != nil // held open for a while only, not to be found open after a restart
	e.mu.Unlock()
	b, err := json.MarshalIndent(c, "", "  ")
	if err == nil {
		err = e.o.Write(e.o.Path, b)
	}
	if err != nil {
		return errors.New("could not save the settings: " + err.Error())
	}
	return nil
}

// saveSoon: buttons must work at once, the file can wait. Call with mu held.
func (e *Engine) saveSoon() {
	if e.saveTimer != nil {
		e.saveTimer.Stop()
	}
	e.saveTimer = time.AfterFunc(2*time.Second, func() {
		if err := e.save(); err != nil {
			log.Printf("talkback: %v", err)
		}
	})
}

func (e *Engine) stopMicTimer() {
	if e.micTimer != nil {
		e.micTimer.Stop()
		e.micTimer = nil
	}
}

// Mic opens or closes the microphone; decide gets the present state. With most > 0 it closes by itself after that
// time, in case the command for letting go of the button gets lost.
func (e *Engine) Mic(decide func(open bool) bool, most time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	open := decide(!e.cfg.Muted)
	e.stopMicTimer()
	e.cfg.Muted = !open
	if open && most > 0 {
		var t *time.Timer
		t = time.AfterFunc(most, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.micTimer == t { // no other command since
				e.micTimer = nil
				e.cfg.Muted = true
				e.saveSoon()
			}
		})
		e.micTimer = t
	}
	e.saveSoon()
}

// Listen switches the output and changes its volume; decide gets the present state.
func (e *Engine) Listen(decide func(on bool, db float64) (bool, float64)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	on, db := decide(!e.cfg.ListenOff, e.cfg.OutDB)
	e.cfg.ListenOff, e.cfg.OutDB = !on, max(-40, min(20, db))
	e.saveSoon()
}

// keepOpen runs a device until the returned function is called, and opens it anew when it fails or was unplugged.
func (e *Engine) keepOpen(what string, side *Side, d Device, run func(quit <-chan struct{}, opened func()) error) func() {
	quit, done := make(chan struct{}), make(chan struct{})
	set := func(s Side) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if s.State+s.Error != side.State+side.Error {
			log.Printf("talkback: %s %q: %s", what, d.Name, map[bool]string{true: s.Error, false: s.State}[s.Error != ""])
		}
		*side = s
	}
	go func() {
		defer close(done)
		for {
			err := run(quit, func() { set(Side{State: "on"}) })
			select {
			case <-quit:
				e.mu.Lock()
				*side = Side{State: "off"}
				e.mu.Unlock()
				return
			default:
			}
			if err == nil {
				err = errors.New("the device has ended")
			}
			set(Side{State: "error", Error: err.Error()})
			select {
			case <-quit:
			case <-time.After(time.Second):
			}
		}
	}()
	return func() { close(quit); <-done }
}

func (e *Engine) startIn(c Config) {
	if c.Off || c.In.None() {
		return
	}
	e.stopIn = e.keepOpen("input", &e.in, c.In, func(quit <-chan struct{}, opened func()) error {
		enc, err := newEncoder(c.Kbps)
		if err != nil {
			return err
		}
		defer enc.close()
		e.cut, e.inLimit, e.frame, e.inGain = lowCut{}, limiter{}, e.frame[:0], 0
		defer e.endTalk()
		return capture(c.In, quit, opened, func(pcm []float32) { e.record(enc, pcm) })
	})
}

// record takes what the input device brings.
func (e *Engine) record(enc *encoder, pcm []float32) {
	c := e.Config()
	switch c.Channels {
	case "1":
		for i := 0; i < len(pcm); i += 2 {
			pcm[i+1] = pcm[i]
		}
	case "2":
		for i := 0; i < len(pcm); i += 2 {
			pcm[i] = pcm[i+1]
		}
	}
	e.cut.process(pcm)
	ramp(pcm, &e.inGain, gainOf(c.InDB))
	e.inLimit.process(pcm)
	e.mu.Lock()
	e.inM.add(pcm)
	e.mu.Unlock()
	if c.Muted || !e.o.Ready() {
		e.endTalk()
		e.frame = e.frame[:0]
		return
	}
	e.frame = append(e.frame, pcm...)
	for len(e.frame) >= 2*frameSize {
		packet, err := enc.encode(e.frame[:2*frameSize])
		e.frame = e.frame[:copy(e.frame, e.frame[2*frameSize:])]
		if err != nil {
			continue
		}
		e.talking = true
		if e.send(0, packet) {
			e.mu.Lock()
			e.sent = time.Now()
			e.mu.Unlock()
		}
	}
}

func (e *Engine) endTalk() {
	if e.talking {
		e.talking = false
		e.send(flagEnd, nil)
	}
}

func (e *Engine) send(flags byte, packet []byte) bool {
	b := make([]byte, headerSize, headerSize+len(packet))
	b[0] = flags
	e.number++
	binary.BigEndian.PutUint16(b[1:], e.number)
	return e.o.Send(append(b, packet...))
}

// ramp changes the volume without a click.
func ramp(pcm []float32, now *float32, want float32) {
	for i := 0; i+1 < len(pcm); i += 2 {
		*now += fadeStep * (want - *now)
		pcm[i] *= *now
		pcm[i+1] *= *now
	}
}

// Receive takes a packet of the other side; src tells several studios apart.
func (e *Engine) Receive(src byte, payload []byte) {
	if c := e.Config(); len(payload) < headerSize || c.Off || c.Out.None() {
		return
	}
	number := binary.BigEndian.Uint16(payload[1:])
	e.play.Lock()
	defer e.play.Unlock()
	s := e.sources[src]
	if payload[0]&flagEnd != 0 {
		if s != nil {
			s.buf.ended, s.number = true, number
		}
		return
	}
	if s == nil {
		dec, err := newDecoder()
		if err != nil {
			return // the output device shows the same error, see startOut
		}
		s = &source{dec: dec, buf: newJitter(), number: number - 1}
		e.sources[src] = s
	}
	s.at = time.Now()
	// A few lost packets are filled in by Opus; it hears itself out within 100 ms.
	if lost := number - s.number - 1; lost > 0 && lost <= 5 && !s.buf.ended {
		for range lost {
			if pcm, err := s.dec.decode(nil); err == nil {
				s.buf.write(pcm)
			}
		}
	}
	s.number = number
	if pcm, err := s.dec.decode(payload[headerSize:]); err == nil {
		s.buf.write(pcm)
	}
}

// Reset forgets all senders; for a new connection.
func (e *Engine) Reset() {
	e.play.Lock()
	defer e.play.Unlock()
	for src := range e.sources {
		e.drop(src)
	}
}

func (e *Engine) drop(src byte) {
	s := e.sources[src]
	e.empty += s.buf.empty
	e.skipped += s.buf.skipped
	s.dec.close()
	delete(e.sources, src)
}

func (e *Engine) startOut(c Config) {
	if c.Off || c.Out.None() {
		e.Reset()
		return
	}
	e.stopOut = e.keepOpen("output", &e.out, c.Out, func(quit <-chan struct{}, opened func()) error {
		if err := loadOpus(); err != nil {
			return err
		}
		var gain float32
		return playback(c.Out, quit, opened, func(pcm []float32) { e.fill(pcm, &gain) })
	})
}

// fill makes what the output device plays next.
func (e *Engine) fill(pcm []float32, gain *float32) {
	c := e.Config()
	clear(pcm)
	e.play.Lock()
	if cap(e.mix) < len(pcm) {
		e.mix = make([]float32, len(pcm))
	}
	mix := e.mix[:len(pcm)]
	for src, s := range e.sources {
		clear(mix)
		s.buf.read(mix)
		if e.o.Gate {
			s.gate.process(mix, c.GateDB)
		}
		for i, v := range mix {
			pcm[i] += v
		}
		if time.Since(s.at) > sourceGone && !s.buf.playing {
			e.drop(src)
		}
	}
	n := min(len(pcm), len(e.test))
	for i, v := range e.test[:n] {
		pcm[i] += v
	}
	e.test = e.test[n:]
	e.play.Unlock()
	loud := gainOf(c.OutDB)
	if c.ListenOff {
		loud = 0
	}
	ramp(pcm, gain, loud)
	e.outLimit.process(pcm)
	e.mu.Lock()
	e.outM.add(pcm)
	e.mu.Unlock()
}

// TestTone plays a short tone left, then right, to find the right device.
func (e *Engine) TestTone() error {
	e.mu.Lock()
	on, off := e.out.State == "on", e.cfg.ListenOff
	e.mu.Unlock()
	if !on {
		return errors.New("choose an output that works first")
	}
	if off {
		return errors.New("listening is switched off")
	}
	const n = rate / 2
	tone := make([]float32, 4*n)
	for i := range 2 * n {
		c, t := i/n, i%n
		edge := min(1, float64(t)/480, float64(n-1-t)/480)
		tone[2*i+c] = float32(0.1 * edge * math.Sin(2*math.Pi*440*float64(1+c)*float64(t)/rate))
	}
	e.play.Lock()
	e.test = tone
	e.play.Unlock()
	return nil
}

func (e *Engine) Status() Status {
	e.play.Lock()
	st := Status{Gate: e.o.Gate, Empty: e.empty, Skipped: e.skipped}
	for _, s := range e.sources {
		st.Empty += s.buf.empty
		st.Skipped += s.buf.skipped
		if !s.buf.ended && time.Since(s.at) < 500*time.Millisecond {
			st.Talking = true
		}
		open := s.gate.open()
		st.Open[0], st.Open[1] = st.Open[0] || open[0], st.Open[1] || open[1]
		st.BufferMS = max(st.BufferMS, int(s.buf.want*1000/rate))
	}
	e.play.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	st.Config, st.In, st.Out = e.cfg, e.in, e.out
	st.In.Levels, st.Out.Levels = meter{}.db(), meter{}.db()
	if st.In.State == "on" {
		st.In.Levels = e.inM.db()
	}
	if st.Out.State == "on" {
		st.Out.Levels = e.outM.db()
	}
	st.Sending = time.Since(e.sent) < 500*time.Millisecond
	return st
}
