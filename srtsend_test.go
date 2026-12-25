package main

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	code := m.Run()
	srtCleanup() // libsrt's threads must not run into the process exit
	os.Exit(code)
}

// The other side takes every call and hangs up at the first data, as SRT Bridge does with a second sender on a signal
// (2026-12-17: up to seven calls a second for minutes).
func TestTurnedAwaySender(t *testing.T) {
	const port = 19177
	ln, err := srtListen("127.0.0.1", port, srtOptions{LatencyMs: 20}, func(id, peer string) (string, int) { return "", 0 })
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var calls atomic.Int32
	go func() {
		for {
			c, _, err := ln.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			go func() { c.Read(make([]byte, 2000)); c.Close() }()
		}
	}()
	cfg := defaultConfig().Tiles[0]
	cfg.Host, cfg.Port, cfg.LatencyMs, cfg.StreamID = "127.0.0.1", port, 20, "x"
	s := newSender(0, cfg, func() {}, nil)
	end, shown := time.Now().Add(4*time.Second), false
	for time.Now().Before(end) {
		s.write(make([]byte, srtPayload))
		shown = shown || strings.Contains(s.snapshot().Error, "another device")
		time.Sleep(5 * time.Millisecond)
	}
	t0 := time.Now()
	s.stop()
	t.Logf("%d calls in 4 s, stop took %v", calls.Load(), time.Since(t0))
	if n := calls.Load(); n < 4 || n > 12 {
		t.Errorf("%d calls in 4 s", n)
	}
	if !shown {
		t.Error("the tile does not say why")
	}
	if s.snapshot().KeyAsked {
		t.Error("nobody asked for a key picture")
	}
}

func TestDialError(t *testing.T) {
	for _, c := range [][3]string{
		{"Connection setup failure: connection timed out", "Connection timeout", "no answer from h:1"},
		{"Connection setup failure: connection timed out", "", "no answer from h:1"},
		{"Connection setup failure: connection rejected", "Incorrect passphrase", "h:1: Incorrect passphrase"},
		{"Connection setup failure: unable to create/configure SRT socket", "", "h:1: unable to create/configure SRT socket"},
	} {
		if got := dialError("h:1", c[0], c[1]).Error(); got != c[2] {
			t.Errorf("%q", got)
		}
	}
}
