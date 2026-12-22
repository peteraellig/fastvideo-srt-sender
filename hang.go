package main

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// A media process that hangs (stuck in a graphics driver, for example) does not end, so nothing restarted it: the SRT
// connection stayed up and the tile went on saying "Sending" without a picture (0.2.13). hangWatch follows the status
// line the process writes every second and says when it has to be restarted. It counts seconds by its own ticks, not by
// the clock, so a PC that wakes up from sleep does not look like a hang.
// This file is the same in fastvideo SRT sender and receiver.
const (
	hangStart        = 30 // seconds until the first status line (opening a card, searching the network for a name)
	hangStatus       = 8  // seconds without a status line after that
	hangPicture      = 6  // status lines with an input picture, but none encoded or decoded, although it worked before
	hangFirstPicture = 20 // the same before the first picture (opening an encoder may take a while)

	// One stuck tile takes the other tiles of its input along when the process is restarted. While those work, that is
	// done once in this time; until then the tile only shows the error.
	hangSpareOthers = 10 * time.Minute
)

type hangTile struct {
	frames uint64
	stuck  int
}

type hangWatch struct {
	mu      sync.Mutex
	silent  int // ticks since the last status line
	seen    bool
	tiles   map[int]*hangTile
	receive hangTile
	fill    uint64
	reason  string // the process has to be restarted
	stuck   map[int]bool
	others  bool // tiles that work, besides the stuck ones
}

func newHangWatch() *hangWatch { return &hangWatch{tiles: map[int]*hangTile{}} }

func (t *hangTile) limit() int {
	if t.frames > 0 {
		return hangPicture
	}
	return hangFirstPicture
}

// tick is called once a second. sparing: a stuck tile was the reason for a restart a short time ago.
func (h *hangWatch) tick(sparing bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.silent++
	limit := hangStatus
	if !h.seen {
		limit = hangStart
	}
	if h.silent > limit {
		return fmt.Sprintf("the media process hung (no sign of life for %d s)", limit)
	}
	if len(h.stuck) > 0 && !(sparing && h.others) {
		for ch := range h.stuck {
			return fmt.Sprintf("the encoder of tile %d hung", ch)
		}
	}
	return h.reason
}

// tileStuck: the encoder of this send tile stands still.
func (h *hangWatch) tileStuck(ch int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stuck[ch]
}

// status takes one status line (kind 3) of a send or receive process.
func (h *hangWatch) status(raw []byte) {
	var s struct {
		Signal bool    `json:"signal"`
		Frames *uint64 `json:"frames"`         // receive process
		Fill   uint64  `json:"in_buffer_peak"` // receive process: most data waiting since the last status
		Tiles  []struct {
			Ch     int    `json:"ch"`
			Frames uint64 `json:"frames"`
			Error  string `json:"error"`
		} `json:"tiles"`
	}
	err := json.Unmarshal(raw, &s)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.silent, h.seen = 0, true
	if err != nil {
		return
	}
	if s.Frames != nil {
		// A decoder that works empties its input all the time, with or without a picture; one that hangs lets it grow.
		r := &h.receive
		if *s.Frames == r.frames && s.Fill > h.fill {
			r.stuck++
		} else {
			r.stuck = 0
		}
		r.frames, h.fill = *s.Frames, s.Fill
		if r.stuck >= r.limit() {
			h.reason = "the decoder hung"
		}
		return
	}
	h.stuck, h.others = map[int]bool{}, false
	for _, x := range s.Tiles {
		t := h.tiles[x.Ch]
		if t == nil {
			t = &hangTile{}
			h.tiles[x.Ch] = t
		}
		// A tile with an error is no hang: the media process tries again by itself every half second.
		if s.Signal && x.Error == "" && x.Frames == t.frames {
			t.stuck++
		} else {
			if x.Frames != t.frames {
				h.others = true
			}
			t.stuck = 0
		}
		t.frames = x.Frames
		if t.stuck >= t.limit() {
			h.stuck[x.Ch] = true
		}
	}
}
