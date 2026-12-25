package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fastvideostreamer/datalink"
	"fastvideostreamer/usbtally"
)

// fakeDevice speaks like the firmware.
type fakeDevice struct {
	mu     sync.Mutex
	chip   string
	kind   string // "" = another program
	id     string
	unit   string
	lines  []string
	opened int
	gone   bool
	small  bool          // the ESP32-S3-Matrix
	slow   time.Duration // so long a question takes
	got    string
}

type fakeLine struct {
	d   *fakeDevice
	out bytes.Buffer
}

func (l *fakeLine) Read(b []byte) (int, error) {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	if l.d.gone {
		return 0, errors.New("pulled out")
	}
	if l.out.Len() == 0 {
		time.Sleep(time.Millisecond)
		return 0, nil
	}
	return l.out.Read(b)
}
func (l *fakeLine) Write(b []byte) (int, error) {
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	if l.d.gone {
		return 0, errors.New("pulled out")
	}
	d := l.d
	if d.kind == "" {
		return len(b), nil
	}
	s := strings.TrimSpace(string(b))
	d.lines = append(d.lines, s)
	if v, ok := strings.CutPrefix(s, "ID "); ok {
		d.id = v
	}
	if strings.HasPrefix(s, "U ") {
		d.unit, d.id = s[2:3], s[4:]
	}
	l.out.WriteString("FVT " + d.kind + " fw=9 chip=" + d.chip + " id=" + d.id + " unit=" + d.unit + " radio=1 outputs=1 display=1\n")
	return len(b), nil
}
func (l *fakeLine) Lines(bool, bool) error { return nil }
func (l *fakeLine) Close() error           { l.d.mu.Lock(); l.d.opened--; l.d.mu.Unlock(); return nil }

func (d *fakeDevice) last() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.lines) == 0 {
		return ""
	}
	return d.lines[len(d.lines)-1]
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never: " + what)
}

func TestUSBLamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tally.json")
	s := newStudioTally(path)
	s.hold = time.Hour // no control room behind it
	u := s.usb
	tx, lamp := &fakeDevice{chip: "AAAAAAAAAAAA"}, &fakeDevice{chip: "BBBBBBBBBBBB"}
	ports := map[string]*fakeDevice{"COM1": tx, "COM2": lamp}
	u.list = func() (out []usbtally.Found, _ error) {
		for _, n := range []string{"COM1", "COM2"} {
			d := ports[n]
			d.mu.Lock()
			if !d.gone {
				out = append(out, usbtally.Found{Port: n, Chip: d.chip})
			}
			d.mu.Unlock()
		}
		return out, nil
	}
	u.open = func(n string) (usbtally.Port, error) {
		d := ports[n]
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.opened > 0 {
			return nil, usbtally.ErrBusy
		}
		d.opened++
		return &fakeLine{d: d}, nil
	}
	u.probe = func(n string) (usbtally.Info, error) {
		d := ports[n]
		d.mu.Lock()
		if d.slow == 0 {
			d.mu.Unlock()
			return u.tell(n, "?")
		}
		wait := d.slow
		d.opened++
		d.mu.Unlock()
		time.Sleep(wait)
		d.mu.Lock()
		d.opened--
		d.mu.Unlock()
		return usbtally.Info{}, usbtally.ErrSilent
	}
	u.flash = func(n string, pick func(bool) (usbtally.Firmware, error), _ bool, p func(int)) error {
		d := ports[n]
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.opened > 0 {
			return usbtally.ErrBusy
		}
		p(50)
		f, err := pick(d.small)
		if err != nil {
			return err
		}
		d.kind, d.id, d.unit, d.got = usbtally.Lamp, "", "0", f.Version
		if d.got == usbtally.Transmitter {
			d.kind, d.id = usbtally.Transmitter, d.chip
		}
		return nil
	}
	for _, k := range []string{usbtally.Transmitter, usbtally.Lamp, usbtally.Matrix} {
		u.firmware[k] = usbtally.Firmware{Version: k}
	}
	s.start()
	stopped := false
	defer func() {
		if !stopped {
			s.stop()
		}
	}()

	if err := u.setUp(lamp.chip, 1); err == nil {
		t.Fatal("a lamp without a transmitter")
	}
	done := func() bool { return !u.state().Job.Running }
	if err := u.setUp(tx.chip, 0); err != nil {
		t.Fatal(err)
	}
	until(t, "transmitter set up", done)
	if e := u.state().Job.Error; e != "" {
		t.Fatal(e)
	}
	if c := newStudioTally(path).config(); c.Transmitter != tx.chip || c.RadioID != tx.chip {
		t.Fatal("not stored", c)
	}
	until(t, "no tally is told", func() bool { return tx.last() == "S ----" })

	for _, unit := range []int{1, 2, 4} { // the same lamp again and again
		if err := u.setUp(lamp.chip, unit); err != nil {
			t.Fatal(err)
		}
		until(t, "lamp set up", done)
		lamp.mu.Lock()
		if lamp.unit != string(rune('0'+unit)) || lamp.id != tx.chip {
			t.Fatal(lamp.unit, lamp.id)
		}
		lamp.mu.Unlock()
	}

	// The small lamp gets its own firmware by itself and cannot become the transmitter.
	lamp.mu.Lock()
	if lamp.got != usbtally.Lamp {
		t.Fatal(lamp.got)
	}
	lamp.small = true
	lamp.mu.Unlock()
	if err := u.setUp(lamp.chip, 3); err != nil {
		t.Fatal(err)
	}
	until(t, "small lamp set up", done)
	if e := u.state().Job.Error; e != "" || lamp.got != usbtally.Matrix || lamp.unit != "3" {
		t.Fatal(e, lamp.got, lamp.unit)
	}
	if err := u.setUp(lamp.chip, 0); err != nil {
		t.Fatal(err)
	}
	until(t, "refused", done)
	if e := u.state().Job.Error; e == "" || lamp.kind != usbtally.Lamp || s.config().Transmitter != tx.chip {
		t.Fatal("a lamp became the transmitter", e)
	}

	// A setup in the middle of a question to the same device waits for it (seen: "another program uses the device").
	lamp.mu.Lock()
	lamp.slow = 300 * time.Millisecond
	lamp.mu.Unlock()
	u.mu.Lock()
	u.watched = time.Now()
	delete(u.known, lamp.chip)
	u.mu.Unlock()
	until(t, "question", func() bool { lamp.mu.Lock(); defer lamp.mu.Unlock(); return lamp.opened > 0 })
	if err := u.setUp(lamp.chip, 2); err != nil {
		t.Fatal(err)
	}
	until(t, "set up after the question", done)
	if e := u.state().Job.Error; e != "" {
		t.Fatal(e)
	}
	lamp.mu.Lock()
	lamp.slow = 0
	lamp.mu.Unlock()

	s.mu.Lock()
	s.cfg.Off = false
	s.mu.Unlock()
	s.frame(datalink.Frame{Type: datalink.Tally, Payload: datalink.EncodeTally(true, []byte{2, 1, 0, 0})})
	until(t, "tally goes out", func() bool { return tx.last() == "S 2100" })
	if err := u.test(1); err == nil {
		t.Fatal("test on a camera that is on air")
	}
	if err := u.test(4); err != nil {
		t.Fatal(err)
	}
	until(t, "test", func() bool { return tx.last() == "S 2102" })
	until(t, "end of the test", func() bool { return tx.last() == "S 2100" })

	tx.mu.Lock()
	tx.gone = true
	tx.mu.Unlock()
	until(t, "loss seen", func() bool { return !u.state().Connected && u.state().Error != "" })
	tx.mu.Lock()
	tx.gone, tx.lines = false, nil
	tx.mu.Unlock()
	until(t, "back by itself", func() bool { return u.state().Connected && tx.last() == "S 2100" })

	// Another device takes the place of the transmitter, the lamps keep their ID.
	tx.mu.Lock()
	tx.gone = true
	tx.mu.Unlock()
	next := &fakeDevice{chip: "CCCCCCCCCCCC"}
	until(t, "line free", func() bool { u.line.Lock(); defer u.line.Unlock(); return u.conn == nil })
	u.line.Lock()
	ports["COM1"] = next
	u.line.Unlock()
	if err := u.setUp(next.chip, 0); err != nil {
		t.Fatal(err)
	}
	until(t, "replaced", done)
	if c := s.config(); u.state().Job.Error != "" || c.Transmitter != next.chip || c.RadioID != tx.chip || next.id != tx.chip {
		t.Fatal(c, next.id, u.state().Job.Error)
	}
	stopped = true
	s.stop()
	if next.opened != 0 {
		t.Fatal("the port stays open")
	}
}
