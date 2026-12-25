package main

import (
	"bytes"
	"testing"
)

func TestNDITally(t *testing.T) {
	cam := "ndi:CAM (1)"
	tiles := []TileConfig{
		{On: true, Source: cam},                         // camera 1, the number of the tile
		{On: true, Source: cam, TallyCam: 3},            // the same source as camera 3
		{On: true, Source: "ndi:CAM (2)", TallyCam: -1}, // none
		{On: false, Source: "ndi:CAM (4)"},              // off
	}
	for _, c := range []struct {
		states [tallyCameras]byte
		valid  bool
		want   int
	}{
		{[4]byte{0, 2, 0, 2}, true, 0},
		{[4]byte{1, 0, 0, 0}, true, 1},
		{[4]byte{1, 0, 2, 0}, true, 2},
		{[4]byte{2, 0, 1, 0}, true, 2},
		{[4]byte{2, 2, 2, 2}, false, 0}, // control room gone
	} {
		got := ndiTally(tiles, c.states, c.valid)
		if got[cam] != c.want || got["ndi:CAM (2)"] != 0 || got["ndi:CAM (4)"] != 0 {
			t.Errorf("%v %v: %v", c.states, c.valid, got)
		}
	}
	if got := ndiTally([]TileConfig{{On: true, Source: "omt:X"}}, [4]byte{2}, true); len(got) != 0 {
		t.Error("only NDI has this light", got)
	}
}

type pipeText struct{ bytes.Buffer }

func (*pipeText) Close() error { return nil }

func TestTallyToMediaProcess(t *testing.T) {
	m, first, second := &mediaProcess{}, &pipeText{}, &pipeText{}
	m.setTally(2) // still starting
	m.setStdin(first)
	m.tallyAgain()
	m.setTally(2)
	m.setTally(1)
	m.setStdin(second) // started again
	m.tallyAgain()
	m.setTally(0)
	if first.String() != "tally 2\ntally 1\n" || second.String() != "tally 1\ntally 0\n" {
		t.Fatalf("%q %q", first.String(), second.String())
	}
}
