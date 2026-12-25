package main

// Talkback (package talkback): connects the sound engine with the data channel of SRT Bridge. It uses the link of the
// card Tally and a connection of its own ("audio"), which only exists while
// a sound device is chosen and the talkback is active (switch in General setup).
// Settings in talkback.json next to config.json, not in the productions: the devices belong to this PC.

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"

	"fastvideostreamer/datalink"
	"fastvideostreamer/talkback"
)

type talkRoom struct {
	eng    *talkback.Engine
	id     string
	events *eventLog // for "Show data", shared with the tally

	apply sync.Mutex // one change of the connection at a time

	mu     sync.Mutex
	wanted string // link from SRT Bridge
	used   string // the one the connection was made with
	link   *datalink.Link
}

func newTalkRoom(path, wanted string, events *eventLog) *talkRoom {
	t := &talkRoom{id: datalink.NewID(), wanted: wanted, events: events}
	t.eng = talkback.New(talkback.Options{
		Path: path, Gate: false, Switch: true, Write: writeConfigFile,
		Send: func(b []byte) bool {
			l := t.current()
			return l != nil && l.Send(datalink.Audio, 0, b)
		},
		Ready: func() bool {
			l := t.current()
			return l != nil && l.HasPeers()
		},
	})
	return t
}

func (t *talkRoom) current() *datalink.Link {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.link
}

func (t *talkRoom) start() {
	t.eng.Start()
	t.connect()
}

func (t *talkRoom) stop() {
	t.eng.Stop() // says goodbye while the connection is still there
	t.setLink("")
}

// setLink takes over another link of the card Tally.
func (t *talkRoom) setLink(link string) {
	t.mu.Lock()
	t.wanted = link
	t.mu.Unlock()
	t.connect()
}

// connect makes the connection fit the link and the chosen devices.
func (t *talkRoom) connect() {
	t.apply.Lock()
	defer t.apply.Unlock()
	t.mu.Lock()
	want, used, old := t.wanted, t.used, t.link
	if !t.eng.Active() {
		want = ""
	}
	if want == used {
		t.mu.Unlock()
		return
	}
	t.link, t.used = nil, want
	t.mu.Unlock()
	if old != nil {
		old.Close() // without t.mu: its callbacks take it
	}
	t.eng.Reset()
	a, err := datalink.Parse(want)
	if err != nil {
		return // no link, or no device
	}
	name, _ := os.Hostname()
	var lastErr string // only used on the goroutine of the link
	l := datalink.Start(a, datalink.Options{
		Role: "studio", Channel: "audio", ID: t.id, Name: name, MaxAge: talkback.MaxAge,
		OnFrame: func(f datalink.Frame) {
			if f.Type == datalink.Audio {
				t.eng.Receive(f.Source, f.Payload)
			}
		},
		OnConnect: func() {
			lastErr = ""
			log.Printf("talkback: connected to SRT Bridge %s", a.Host)
			t.events.add("Connection for talkback made")
		},
		OnLost: func(err error) {
			if err.Error() != lastErr {
				lastErr = err.Error()
				log.Printf("talkback: no connection to SRT Bridge %s: %v", a.Host, err)
				t.events.add("No connection for talkback: " + err.Error())
			}
		},
	})
	t.mu.Lock()
	t.link = l
	t.mu.Unlock()
}

type talkState struct {
	talkback.Status
	HasLink bool            `json:"has_link"`
	Link    datalink.Status `json:"link"`
}

func (t *talkRoom) state() talkState {
	st := talkState{Status: t.eng.Status()}
	t.mu.Lock()
	defer t.mu.Unlock()
	st.HasLink = t.wanted != ""
	if t.link != nil {
		st.Link = t.link.Status()
	}
	return st
}

func (t *talkRoom) handlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/talkback", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, t.state()) })
	mux.HandleFunc("GET /api/talkback/devices", func(w http.ResponseWriter, r *http.Request) {
		in, out, err := talkback.Devices()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string][]talkback.Device{"in": in, "out": out})
	})
	// What the request does not name stays as it is.
	mux.HandleFunc("PUT /api/talkback", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		if !readBody(w, r, &body) {
			return
		}
		var wrong error
		err := t.eng.Update(func(c *talkback.Config) {
			var in struct {
				*talkback.Config
				In  *talkback.Device `json:"in"` // a device is replaced as a whole
				Out *talkback.Device `json:"out"`
			}
			before := *c
			in.Config = c
			if wrong = json.Unmarshal(body, &in); wrong != nil {
				*c = before
				return
			}
			if in.In != nil {
				c.In = *in.In
			}
			if in.Out != nil {
				c.Out = *in.Out
			}
		})
		if err == nil {
			err = wrong
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		t.connect()
		writeJSON(w, t.state())
	}))
	mux.HandleFunc("POST /api/talkback/test", sameOrigin(func(w http.ResponseWriter, r *http.Request) { answer(w, t.eng.TestTone()) }))
}
