package main

// Camera control: lets the control room (FastVideo Receiver) reach the cameras of this studio over the data channel of
// SRT Bridge (package camnet): VISCA over IP and the web page of the camera, nothing else. It uses the link of the
// data channel and a connection of its own ("lan"), which only exists while it is active and a camera is entered.
// When the control room is gone, this side stops the cameras.
//
// The settings are in cameras.json next to config.json, not in the productions: the addresses belong to this place.

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"fastvideostreamer/camnet"
	"fastvideostreamer/datalink"
)

type camerasConfig struct {
	On    bool                   `json:"on"`
	Cams  [camnet.Cameras]string `json:"cameras"` // addresses in the studio, "" = none
	Added []string               `json:"added"`   // addresses this program has given this PC in the network of the cameras
}

func (c *camerasConfig) validate() error {
	for i, a := range c.Cams {
		a, err := camnet.CheckCamera(a)
		if err != nil {
			return err
		}
		if a != "" && slices.Contains(c.Cams[:i], a) {
			return errors.New("two cameras have the same address")
		}
		c.Cams[i] = a
	}
	return nil
}

type studioCameras struct {
	path   string
	id     string
	events *eventLog // for "Show data", shared with the tally
	net    *camnet.Studio

	apply sync.Mutex // one change at a time

	mu     sync.Mutex
	cfg    camerasConfig
	wanted string // link from SRT Bridge
	used   string // the one the connection was made with
	link   *datalink.Link
}

func newStudioCameras(path, wanted string, events *eventLog) *studioCameras {
	c := &studioCameras{path: path, id: datalink.NewID(), wanted: wanted, events: events}
	b, err := os.ReadFile(path)
	if err == nil {
		var cfg camerasConfig
		if err = json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &cfg); err == nil {
			err = cfg.validate()
		}
		if err == nil {
			c.cfg = cfg
		} else {
			log.Printf("camera control: %s could not be used, starting without: %v", path, err)
			os.WriteFile(path+".damaged", b, 0o600)
		}
	}
	c.net = camnet.NewStudio(camnet.Options{
		Send: func(typ, cam byte, b []byte) bool {
			l := c.current()
			return l != nil && l.Send(typ, cam, b)
		},
		Event: func(s string) {
			log.Printf("camera control: %s", s)
			events.add(s)
		},
	})
	return c
}

func (c *studioCameras) current() *datalink.Link {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.link
}

func (c *studioCameras) config() camerasConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

func (c *studioCameras) start() { c.apply.Lock(); defer c.apply.Unlock(); c.connect() }

func (c *studioCameras) stop() {
	c.net.Close() // first: it stops driven cameras
	c.setLink("")
}

func (c *studioCameras) setLink(link string) {
	c.apply.Lock()
	defer c.apply.Unlock()
	c.mu.Lock()
	c.wanted = link
	c.mu.Unlock()
	c.connect()
}

// connect makes cameras and connection fit the settings; call with apply held.
func (c *studioCameras) connect() {
	cfg := c.config()
	any := cfg.Cams != [camnet.Cameras]string{}
	if !cfg.On {
		cfg.Cams = [camnet.Cameras]string{}
	}
	c.net.Set(cfg.Cams)
	c.mu.Lock()
	want, old := c.wanted, c.link
	if !cfg.On || !any {
		want = ""
	}
	if want == c.used {
		c.mu.Unlock()
		return
	}
	c.link, c.used = nil, want
	c.mu.Unlock()
	if old != nil {
		old.Close() // without c.mu: its callbacks take it
	}
	c.net.Lost()
	a, err := datalink.Parse(want)
	if err != nil {
		return // no link, no camera or switched off
	}
	name, _ := os.Hostname()
	var lastErr string // only used on the goroutine of the link
	l := datalink.Start(a, datalink.Options{
		Role: "studio", Channel: "lan", ID: c.id, Name: name,
		OnFrame: func(f datalink.Frame) { c.net.Receive(f.Type, f.Camera, f.Payload, f.Age) },
		OnConnect: func() {
			lastErr = ""
			log.Printf("camera control: connected to SRT Bridge %s", a.Host)
			c.events.add("Connection for camera control made")
		},
		OnLost: func(err error) {
			c.net.Lost()
			if err.Error() != lastErr {
				lastErr = err.Error()
				log.Printf("camera control: no connection to SRT Bridge %s: %v", a.Host, err)
				c.events.add("No connection for camera control: " + err.Error())
			}
		},
	})
	c.mu.Lock()
	c.link = l
	c.mu.Unlock()
}

func (c *studioCameras) update(change func(*camerasConfig) error) error {
	c.apply.Lock()
	defer c.apply.Unlock()
	return c.updateLocked(change)
}

// updateLocked: call with apply held.
func (c *studioCameras) updateLocked(change func(*camerasConfig) error) error {
	next := c.config()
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
	if err := writeConfigFile(c.path, b); err != nil {
		return errors.New("could not save the settings: " + err.Error())
	}
	c.mu.Lock()
	c.cfg = next
	c.mu.Unlock()
	c.connect()
	return nil
}

// setOwn gives this PC one more address in the network of the cameras; "" takes all added ones away. Windows asks for
// administrator rights.
func (c *studioCameras) setOwn(adapter int, addr string) error {
	c.apply.Lock()
	defer c.apply.Unlock()
	addr = strings.TrimSpace(addr)
	cfg := c.config()
	change := camnet.Change{Script: filepath.Join(filepath.Dir(c.path), "camera-network.cmd")}
	var added []string
	if addr == "" {
		change.Remove = cfg.Added
	} else {
		if camnet.OnThisPC(addr) {
			return errors.New("this PC has this address already")
		}
		if slices.Contains(cfg.Cams[:], addr) {
			return errors.New("this is the address of a camera, the PC needs another one")
		}
		change.Adapter, change.Add, change.Source = adapter, []string{addr}, true
		added = append(slices.Clone(cfg.Added), addr)
	}
	err := change.Run()
	if err != nil && (addr == "" || !camnet.OnThisPC(addr)) {
		return err
	}
	if saved := c.updateLocked(func(n *camerasConfig) error { n.Added = added; return nil }); err == nil {
		err = saved
	}
	return err
}

type cameraWay struct {
	Way string `json:"way"` // adapter through which the camera is reached directly, "" = none
	Own string `json:"own"` // address of this PC there
}

type camerasState struct {
	camerasConfig
	HasLink  bool                      `json:"has_link"`
	Link     datalink.Status           `json:"link"`
	Info     camnet.Info               `json:"info"`
	Ways     [camnet.Cameras]cameraWay `json:"ways"`
	Adapters []camnet.Adapter          `json:"adapters,omitempty"`
}

func (c *studioCameras) state(adapters bool) camerasState {
	st := camerasState{camerasConfig: c.config(), Info: c.net.Info()}
	if adapters {
		st.Adapters = camnet.Adapters()
	}
	for i, a := range st.Cams {
		if a != "" {
			st.Ways[i].Way, st.Ways[i].Own = camnet.Way(a)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st.HasLink = c.wanted != ""
	if c.link != nil {
		st.Link = c.link.Status()
	}
	return st
}

func (c *studioCameras) handlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/cameras", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, c.state(r.URL.Query().Has("adapters")))
	})
	done := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, c.state(true))
	}
	// What the request does not name stays as it is.
	mux.HandleFunc("PUT /api/cameras", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			On   *bool                   `json:"on"`
			Cams *[camnet.Cameras]string `json:"cameras"`
		}
		if !readBody(w, r, &in) {
			return
		}
		done(w, c.update(func(n *camerasConfig) error {
			if in.On != nil {
				n.On = *in.On
			}
			if in.Cams != nil {
				n.Cams = *in.Cams
			}
			return nil
		}))
	}))
	mux.HandleFunc("POST /api/cameras/network", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Adapter int    `json:"adapter"`
			Addr    string `json:"addr"` // "" = take the added ones away
		}
		if readBody(w, r, &in) {
			done(w, c.setOwn(in.Adapter, in.Addr))
		}
	}))
}
