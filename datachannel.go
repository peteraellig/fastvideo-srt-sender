package main

// "Show data" in General setup: what comes and goes on the data channel of SRT Bridge, to see whether something
// arrives and what. Counters come from package datalink, the messages from eventLog. The link is never part of it.

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"fastvideostreamer/datalink"
)

const eventLimit = 100

type dataEvent struct {
	N     uint64 `json:"n"` // of the last time it came
	At    string `json:"at"`
	Text  string `json:"text"`
	Times int    `json:"times"` // in a row: the control room sends every change several times
}

// eventLog keeps the last messages, the newest at the end. It is only in memory.
type eventLog struct {
	mu   sync.Mutex
	n    uint64
	list []dataEvent
}

func (e *eventLog) add(text string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.n++
	if i := len(e.list) - 1; i >= 0 && e.list[i].Text == text {
		e.list[i].N = e.n
		e.list[i].Times++
		return
	}
	e.list = append(e.list, dataEvent{e.n, time.Now().Format("15:04:05.000"), text, 1})
	if len(e.list) > eventLimit {
		e.list = append([]dataEvent{}, e.list[len(e.list)-eventLimit:]...)
	}
}

func (e *eventLog) all() []dataEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]dataEvent{}, e.list...)
}

func tallyText(valid bool, states []byte) string {
	if !valid {
		return "Tally: the mixer of the control room is missing"
	}
	words := map[byte]string{datalink.Off: "off", datalink.Preview: "PREVIEW", datalink.Program: "PROGRAM"}
	var s []string
	for i, v := range states {
		s = append(s, "camera "+strconv.Itoa(i+1)+" "+words[v])
	}
	return "Tally: " + strings.Join(s, ", ")
}

type connectionData struct {
	Active  bool            `json:"active"`
	Link    datalink.Status `json:"link"`
	Traffic []datalink.Flow `json:"traffic"`
}

func connectionOf(l *datalink.Link) connectionData {
	if l == nil {
		return connectionData{Traffic: []datalink.Flow{}}
	}
	return connectionData{true, l.Status(), l.Traffic()}
}

func dataHandlers(mux *http.ServeMux, s *studioTally, t *talkRoom, c *studioCameras) {
	mux.HandleFunc("GET /api/data", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		l := s.link
		s.mu.Unlock()
		writeJSON(w, map[string]any{"tally": connectionOf(l), "talkback": connectionOf(t.current()), "cameras": connectionOf(c.current()), "events": s.events.all()})
	})
}
