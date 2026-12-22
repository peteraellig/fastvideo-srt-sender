package main

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// Helpers around the SRT connections and media processes of the tiles (0.2.14).
// This file is the same in fastvideo SRT sender and receiver.

// failLog writes why a tile has no connection: once per reason, not at every attempt.
type failLog struct{ last string }

func (f *failLog) failed(who string, err error) {
	if msg := err.Error(); msg != f.last {
		f.last = msg
		log.Printf("%s: no connection: %s (keeps trying; logged again when the reason changes)", who, msg)
	}
}

func (f *failLog) connected() { f.last = "" }

// shortLinks notices a caller whose connections are accepted and closed again at once. SRT Bridge does that when another
// device is already sending on the signal; on 2026-12-17 four tiles called up to seven times a second for minutes, each
// time with a new key picture. A connection that was lost is still called again at once; only from the third short one in
// a row on the caller waits half a second in between.
type shortLinks struct{ n int }

const (
	shortLink      = 3 * time.Second
	shortLinkLimit = 3
	shortLinkWait  = 500 * time.Millisecond
	shortLinkText  = "the other side accepts and closes at once: is another device sending with this stream ID?"
)

// ended: how long to wait before the next call; note is set when the reason is to be shown instead of "connection lost".
func (s *shortLinks) ended(lasted time.Duration) (wait time.Duration, note string) {
	if lasted >= shortLink {
		s.n = 0
		return 0, ""
	}
	if s.n++; s.n < shortLinkLimit {
		return 0, ""
	}
	return shortLinkWait, shortLinkText
}

// stopList ends connections and media processes in the background: a tile that is still calling takes up to 1 s to stop,
// a media process up to 3 s, and the interface waited for each of them in turn. What starts meanwhile waits for them
// (settled), because it may need the same input card, port or stream ID.
type stopList struct {
	mu   sync.Mutex
	open map[chan struct{}]bool
}

func (l *stopList) add(stop func()) {
	done := make(chan struct{})
	l.mu.Lock()
	if l.open == nil {
		l.open = map[chan struct{}]bool{}
	}
	l.open[done] = true
	l.mu.Unlock()
	go func() {
		stop()
		l.mu.Lock()
		delete(l.open, done)
		l.mu.Unlock()
		close(done)
	}()
}

// settled is closed when everything that is stopping now has ended; nil when nothing is.
func (l *stopList) settled() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.open) == 0 {
		return nil
	}
	var wait []chan struct{}
	for c := range l.open {
		wait = append(wait, c)
	}
	all := make(chan struct{})
	go func() {
		for _, c := range wait {
			<-c
		}
		close(all)
	}()
	return all
}

func (l *stopList) wait() {
	if c := l.settled(); c != nil {
		<-c
	}
}

// waitFor returns false when quit closed first. A nil channel means there is nothing to wait for.
func waitFor(c <-chan struct{}, quit <-chan struct{}) bool {
	if c == nil {
		return true
	}
	select {
	case <-c:
		return true
	case <-quit:
		return false
	}
}

// streamCommands turns the tiles a send process runs into the ones it should run, as lines for its stdin. Tiles that do
// not change are not touched. The key is the tile number, the value its --stream text.
func streamCommands(from, to map[int]string) []string {
	var list []string
	for ch := 1; ch <= 8; ch++ {
		was, now := from[ch], to[ch]
		if was == now {
			continue
		}
		if was != "" {
			list = append(list, fmt.Sprintf("remove %d", ch))
		}
		if now != "" {
			list = append(list, "add "+now)
		}
	}
	return list
}
