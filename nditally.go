package main

// Tally light of NDI cameras: the media process that gets the picture of the camera tells it over the same connection
// whether it is on air, as vMix does. Nothing has to be entered: the tile shows the tally of a camera of the control
// room (tally_cam), and its NDI source gets that state. Independent of camera control (cameras.go).
//
// Not done with VISCA: "Tally Red" of the BirdDog X1 Ultra (firmware 6.3.102) only switches the whole light on or off,
// "Tally Green" is a syntax error.

import (
	"fmt"
	"strings"

	"fastvideostreamer/datalink"
)

// tallyChanged never waits: it is called with locks held.
func (e *Engine) tallyChanged() {
	select {
	case e.tallyKick <- struct{}{}:
	default:
	}
}

func (e *Engine) cameraLights(tally func() ([tallyCameras]byte, bool)) {
	for range e.tallyKick {
		states, valid := tally()
		e.mu.Lock()
		want := ndiTally(e.cfg.Tiles[:], states, valid)
		for src, m := range e.media {
			if strings.HasPrefix(src, "ndi:") {
				m.setTally(want[src])
			}
		}
		e.mu.Unlock()
	}
}

// ndiTally: the state of each NDI source. Several tiles may send the same source, the highest state counts.
func ndiTally(tiles []TileConfig, states [tallyCameras]byte, valid bool) map[string]int {
	want := map[string]int{}
	for i, t := range tiles {
		cam := t.TallyCam
		if cam == 0 {
			cam = i + 1
		}
		if !valid || !t.On || !strings.HasPrefix(t.Source, "ndi:") || cam < 1 || cam > tallyCameras {
			continue
		}
		if s := int(states[cam-1]); s <= datalink.Program {
			want[t.Source] = max(want[t.Source], s)
		}
	}
	return want
}

func (m *mediaProcess) setTally(state int) {
	m.tallyMu.Lock()
	defer m.tallyMu.Unlock()
	if state != m.tally {
		m.tally = state
		m.feed(fmt.Appendf(nil, "tally %d\n", state))
	}
}

// tallyAgain: a process that has just started knows no tally yet.
func (m *mediaProcess) tallyAgain() {
	m.tallyMu.Lock()
	defer m.tallyMu.Unlock()
	if m.tally != 0 {
		m.feed(fmt.Appendf(nil, "tally %d\n", m.tally))
	}
}
