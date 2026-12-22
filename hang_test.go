package main

import (
	"fmt"
	"testing"
)

func sendStatus(signal bool, frames1, frames2 int, err1 string) []byte {
	return []byte(fmt.Sprintf(`{"signal":%v,"tiles":[{"ch":1,"frames":%d,"error":%q},{"ch":2,"frames":%d,"error":""}]}`, signal, frames1, err1, frames2))
}

func TestHangNoStatus(t *testing.T) {
	h := newHangWatch()
	for i := 0; i < hangStart; i++ {
		if r := h.tick(false); r != "" {
			t.Fatalf("restart while starting, second %d: %s", i, r)
		}
	}
	if h.tick(false) == "" {
		t.Fatal("no restart although the process never said anything")
	}
	h = newHangWatch()
	h.status(sendStatus(false, 0, 0, ""))
	for i := 0; i < hangStatus; i++ {
		if r := h.tick(false); r != "" {
			t.Fatalf("too early: %s", r)
		}
	}
	if h.tick(false) == "" {
		t.Fatal("silence not noticed")
	}
}

func TestHangSend(t *testing.T) {
	run := func(signal bool, err1 string, move2 bool, sparing bool) string {
		h := newHangWatch()
		h.status(sendStatus(true, 50, 50, ""))
		for i := 1; i <= 60; i++ {
			f2 := 50
			if move2 {
				f2 += 50 * i
			}
			h.status(sendStatus(signal, 50, f2, err1))
			if r := h.tick(sparing); r != "" {
				return r
			}
		}
		return ""
	}
	if run(true, "", true, false) == "" {
		t.Error("stuck tile not noticed")
	}
	if r := run(true, "", true, true); r != "" {
		t.Errorf("working tile not spared: %s", r)
	}
	if run(true, "", false, true) == "" {
		t.Error("all tiles stuck: there is nobody to spare")
	}
	if r := run(false, "", false, false); r != "" {
		t.Errorf("no input signal is no hang: %s", r)
	}
	if r := run(true, "encode: failed", true, false); r != "" {
		t.Errorf("a tile that reports an error is no hang: %s", r)
	}
}

func TestHangReceive(t *testing.T) {
	st := func(frames, fill int) []byte {
		return []byte(fmt.Sprintf(`{"signal":false,"frames":%d,"in_buffer_peak":%d}`, frames, fill))
	}
	h := newHangWatch()
	h.status(st(50, 9000))
	for i := 0; i < 60; i++ { // no picture, but the input is read: the sender is away or sends no key picture yet
		h.status(st(50, 9000+i%2*500))
		if r := h.tick(false); r != "" {
			t.Fatalf("a missing picture alone is no hang: %s", r)
		}
	}
	for i := 1; i <= hangPicture; i++ {
		h.status(st(50, 9500+i*1000000))
	}
	if h.tick(false) == "" {
		t.Fatal("stuck decoder not noticed")
	}
}
