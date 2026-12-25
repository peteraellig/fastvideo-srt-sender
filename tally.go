package main

// Tally in the studio: comes from the control room (FastVideo Receiver, tab Control room) over the data channel of
// SRT Bridge, is shown in the interface and handed on to the lamps of CameraTally TX by HTTP.
//
// The control room only sends changes; at every new connection the studio asks once for everything (datalink.Ask).
// A short break keeps the last state for tallyHold, so that the red light of the camera on air does not blink. After
// that the state is unknown: "no tally", lamps off.
//
// CameraTally TX: every command switches it to its API source, and there it has no time limit - a lamp stays as it
// was told. So nothing is sent before the first tally has come, and the lamps are put out when the tally is lost,
// when the settings change and when the program ends.
//
// The settings are in tally.json next to config.json, not in the productions: they hold the key of the bridge.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fastvideostreamer/datalink"
)

const (
	tallyCameras = 4
	tallyHold    = 3 * time.Second
	lampRefresh  = 5 * time.Second // a CameraTally TX that was restarted gets its state again
)

type TallyConfig struct {
	Link     string            `json:"link"`      // from SRT Bridge, holds the key; "" = no tally
	LampAddr string            `json:"lamp_addr"` // CameraTally TX; "" = none
	LampUser string            `json:"lamp_user"`
	LampPass string            `json:"lamp_pass"`
	Lamps    [tallyCameras]int `json:"lamps"` // lamp number of each camera, 0 = none
	Off      bool              `json:"off"`   // switched off in General setup; the talkback still uses the link

	// Lamps by USB (usblamps.go): number of the chip of the transmitter, "" = none, and the ID its lamps listen to.
	Transmitter string `json:"transmitter"`
	RadioID     string `json:"radio_id"`
}

// inUse is the link the tally itself connects with.
func (c *TallyConfig) inUse() string {
	if c.Off {
		return ""
	}
	return c.Link
}

func (c *TallyConfig) validate() error {
	c.Link, c.LampUser = strings.TrimSpace(c.Link), strings.TrimSpace(c.LampUser)
	c.LampAddr = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(c.LampAddr), "http://"), "/")
	if c.Link != "" {
		if _, err := datalink.Parse(c.Link); err != nil {
			return err
		}
	}
	if c.LampAddr != "" {
		u, err := url.Parse("http://" + c.LampAddr)
		if err != nil || u.Hostname() == "" || u.Host != c.LampAddr {
			return errors.New("the address of CameraTally is an IP address or a name, for example 192.168.1.50")
		}
	}
	for _, s := range []string{c.Transmitter, c.RadioID} {
		if s != "" && !chipText.MatchString(s) {
			return errors.New("the number of the transmitter is wrong")
		}
	}
	for _, n := range c.Lamps {
		if n < 0 || n > 16 {
			return errors.New("lamps are 1 to 16, 0 = none")
		}
	}
	return nil
}

type studioTally struct {
	path   string
	id     string
	hold   time.Duration
	events *eventLog // for "Show data"
	// The talkback uses the same link; set before the interface starts.
	onLink func(string)
	usb    *usbLamps
	onTally func() // the state has changed; set before start, must not wait

	apply sync.Mutex // one change of the settings at a time

	mu      sync.Mutex
	cfg     TallyConfig
	link    *datalink.Link
	got     bool // tally has come since the link was set
	valid   bool
	states  [tallyCameras]byte
	present time.Time // when the control room was last there
	lampErr string
	lampAt  time.Time // last command CameraTally accepted

	sending sync.Mutex // one command to the lamps at a time; taken before mu
	kick    chan struct{}
	quit    chan struct{}
	ended   sync.WaitGroup
}

func newStudioTally(path string) *studioTally {
	s := &studioTally{path: path, id: datalink.NewID(), hold: tallyHold, events: &eventLog{}, kick: make(chan struct{}, 1), quit: make(chan struct{})}
	s.cfg.Lamps, s.cfg.Off = [tallyCameras]int{1, 2, 3, 4}, true
	s.usb = newUSBLamps(s)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	cfg := s.cfg
	if err == nil {
		b := bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
		var has struct {
			Off *bool `json:"off"`
		}
		if err = json.Unmarshal(b, &cfg); err == nil && json.Unmarshal(b, &has) == nil && has.Off == nil {
			cfg.Off = cfg.Link == "" // stored before there was a switch: on when it was set up
		}
	}
	if err == nil {
		err = cfg.validate()
	}
	if err != nil {
		log.Printf("tally: %s could not be used, starting without tally: %v", path, err)
		os.WriteFile(path+".damaged", b, 0o600)
		return s
	}
	s.cfg = cfg
	return s
}

func (s *studioTally) start() {
	s.ended.Add(2)
	go s.watch()
	go s.lampLoop()
	s.usb.start()
	s.apply.Lock()
	defer s.apply.Unlock()
	s.startLink()
}

func (s *studioTally) stop() {
	s.usb.stop() // first: a setup that is just running stores its result
	s.apply.Lock()
	defer s.apply.Unlock()
	close(s.quit)
	s.stopLink()
	s.ended.Wait()
	s.lampsOff()
}

func (s *studioTally) config() TallyConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *studioTally) set(next TallyConfig) error {
	return s.update(func(c *TallyConfig) error { *c = next; return nil })
}

func (s *studioTally) update(change func(*TallyConfig) error) error {
	s.apply.Lock()
	defer s.apply.Unlock()
	old := s.config()
	next := old
	if err := change(&next); err != nil {
		return err
	}
	if err := next.validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeConfigFile(s.path, b); err != nil {
		return errors.New("could not save the settings: " + err.Error())
	}
	if next == old {
		return nil
	}
	relink := next.inUse() != old.inUse()
	if relink {
		s.stopLink()
		s.mu.Lock()
		s.got, s.valid = false, false // before the lamps go out, so that lampLoop does not switch them on again
		s.mu.Unlock()
	}
	if relink || next.LampAddr != old.LampAddr || next.Lamps != old.Lamps {
		s.lampsOff() // still with the old settings
	}
	s.mu.Lock()
	s.cfg, s.lampErr, s.lampAt = next, "", time.Time{}
	s.mu.Unlock()
	if relink {
		s.startLink()
	}
	if next.Link != old.Link && s.onLink != nil {
		s.onLink(next.Link)
	}
	s.poke()
	return nil
}

func (s *studioTally) startLink() {
	cfg := s.config()
	a, err := datalink.Parse(cfg.inUse())
	if err != nil {
		return // no link or switched off; validate has checked the others
	}
	name, _ := os.Hostname()
	var lastErr string // only used on the goroutine of the link
	s.mu.Lock()
	defer s.mu.Unlock()
	s.link = datalink.Start(a, datalink.Options{
		Role: "studio", Channel: "ctl", ID: s.id, Name: name, OnFrame: s.frame,
		OnConnect: func() {
			lastErr = ""
			log.Printf("tally: connected to SRT Bridge %s", a.Host)
			s.events.add("Connection for tally made, asking for the present state")
		},
		OnLost: func(err error) {
			if err.Error() != lastErr {
				lastErr = err.Error()
				log.Printf("tally: no connection to SRT Bridge %s: %v", a.Host, err)
				s.events.add("No connection for tally: " + err.Error())
			}
		},
	})
}

func (s *studioTally) stopLink() {
	s.mu.Lock()
	l := s.link
	s.link = nil
	s.mu.Unlock()
	if l != nil {
		l.Close() // without s.mu: its callbacks take it
	}
}

func (s *studioTally) frame(f datalink.Frame) {
	if f.Type != datalink.Tally {
		return
	}
	valid, states, ok := datalink.DecodeTally(f.Payload)
	if !ok {
		return
	}
	s.events.add(tallyText(valid, states))
	var next [tallyCameras]byte
	copy(next[:], states)
	s.mu.Lock()
	changed := !s.got || valid != s.valid || next != s.states
	s.got = s.got || valid
	s.valid, s.states, s.present = valid, next, time.Now()
	s.mu.Unlock()
	if changed {
		s.poke()
	}
}

// present4 is what the lamps by USB show.
func (s *studioTally) present4() (states [tallyCameras]byte, valid bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states, s.valid && !s.cfg.Off
}

func (s *studioTally) poke() {
	s.usb.poke()
	if s.onTally != nil {
		s.onTally()
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// watch notices when the control room is gone for longer than hold.
func (s *studioTally) watch() {
	defer s.ended.Done()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
		}
		s.mu.Lock()
		if s.link != nil {
			if l := s.link.Status(); l.Connected && len(l.Peers) > 0 {
				s.present = time.Now()
			}
		}
		lost := s.valid && time.Since(s.present) > s.hold
		if lost {
			s.valid = false
		}
		s.mu.Unlock()
		if lost {
			log.Printf("tally: the control room is gone, no tally")
			s.events.add("The control room is gone, no tally")
			s.poke()
		}
	}
}

// ---- lamps ----

func (s *studioTally) lampLoop() {
	defer s.ended.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last, at := "", time.Time{}
	for {
		select {
		case <-s.quit:
			return
		case <-s.kick:
		case <-t.C:
		}
		s.sending.Lock()
		s.mu.Lock()
		cfg, got, states := s.cfg, s.got, s.states
		if !s.valid {
			states = [tallyCameras]byte{}
		}
		s.mu.Unlock()
		q := lampQuery(cfg.Lamps, states)
		what := cfg.LampAddr + "?" + q
		if cfg.LampAddr == "" || !got || q == "" {
			last = ""
		} else if what != last || time.Since(at) >= lampRefresh {
			err := lampCommand(cfg, q)
			last, at = what, time.Now()
			if err != nil {
				last = "" // again at the next tick
			}
			s.lampResult(cfg, err)
		}
		s.sending.Unlock()
	}
}

func (s *studioTally) lampResult(cfg TallyConfig, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg != cfg {
		return // the answer belongs to earlier settings
	}
	if text != s.lampErr {
		if err != nil {
			log.Printf("tally: CameraTally %s: %s", cfg.LampAddr, text)
		} else {
			log.Printf("tally: CameraTally %s answers again", cfg.LampAddr)
		}
	}
	if s.lampErr = text; err == nil {
		s.lampAt = time.Now()
	}
}

// lampsOff puts the lamps out if this program has switched them.
func (s *studioTally) lampsOff() {
	s.sending.Lock()
	defer s.sending.Unlock()
	s.mu.Lock()
	cfg, used := s.cfg, !s.lampAt.IsZero()
	s.mu.Unlock()
	if q := lampQuery(cfg.Lamps, [tallyCameras]byte{}); used && q != "" {
		if err := lampCommand(cfg, q); err != nil {
			log.Printf("tally: the lamps could not be put out: %v", err)
		}
	}
}

// lampQuery names every lamp in use once more, so one command brings the whole state. CameraTally carries it out in
// the order off, preview, program; the other lamps stay as they are.
func lampQuery(lamps [tallyCameras]int, states [tallyCameras]byte) string {
	lists := map[byte][]string{}
	for i, n := range lamps {
		if n > 0 {
			lists[states[i]] = append(lists[states[i]], strconv.Itoa(n))
		}
	}
	var q []string
	for _, p := range []struct {
		name  string
		state byte
	}{{"off", datalink.Off}, {"prv", datalink.Preview}, {"pgm", datalink.Program}} {
		if l := lists[p.state]; l != nil {
			q = append(q, p.name+"="+strings.Join(l, ","))
		}
	}
	return strings.Join(q, "&")
}

var lampClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true}, // the web server of the ESP32 takes one connection at a time
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func lampCommand(cfg TallyConfig, query string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", "http://"+cfg.LampAddr+"/api/tally?"+query, nil)
	if err != nil {
		return err
	}
	if cfg.LampUser != "" {
		r.SetBasicAuth(cfg.LampUser, cfg.LampPass)
	}
	res, err := lampClient.Do(r)
	if err != nil {
		return errors.New("does not answer")
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return errors.New("wants another user or password")
	}
	return fmt.Errorf("answered %s", res.Status)
}

// ---- interface ----

type tallyState struct {
	Bridge   string             `json:"bridge"` // host:port of the link, "" = no link
	Link     datalink.Status    `json:"link"`
	Valid    bool               `json:"valid"`
	States   [tallyCameras]byte `json:"states"`
	LampAddr string             `json:"lamp_addr"`
	LampUser string             `json:"lamp_user"`
	HasPass  bool               `json:"has_pass"`
	Lamps    [tallyCameras]int  `json:"lamps"`
	LampOK   bool               `json:"lamp_ok"`
	LampErr  string             `json:"lamp_error"`
	Off      bool               `json:"off"`
}

func (s *studioTally) state() tallyState {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg
	st := tallyState{Valid: s.valid, States: s.states, LampAddr: c.LampAddr, LampUser: c.LampUser, HasPass: c.LampPass != "",
		Lamps: c.Lamps, LampOK: s.lampErr == "" && !s.lampAt.IsZero(), LampErr: s.lampErr, Off: c.Off}
	if a, err := datalink.Parse(c.Link); err == nil {
		st.Bridge = a.Host
	}
	if s.link != nil {
		st.Link = s.link.Status()
	}
	return st
}

func (s *studioTally) handlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tally", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.state()) })
	mux.HandleFunc("PUT /api/tally", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		if !readBody(w, r, &body) {
			return
		}
		// What the request does not name stays as it is.
		if err := s.update(func(c *TallyConfig) error {
			old := *c
			in := struct {
				*TallyConfig
				KeepLink bool `json:"keep_link"` // the page knows neither the link nor the password
				KeepPass bool `json:"keep_pass"`
			}{TallyConfig: c}
			if err := json.Unmarshal(body, &in); err != nil {
				return errors.New("bad request")
			}
			if in.KeepLink {
				c.Link = old.Link
			}
			if in.KeepPass {
				c.LampPass = old.LampPass
			}
			return nil
		}); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, s.state())
	}))
}
