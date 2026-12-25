package usbtally

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"
)

func TestParseInfo(t *testing.T) {
	i, ok := parseInfo("FVT lamp fw=0.2.0 chip=AABBCCDDEEFF unit=3 id=112233445566 signal=1 battery=87 display=1")
	if !ok || i.Kind != Lamp || i.FW != "0.2.0" || i.Unit != 3 || i.ID != "112233445566" || i.Battery != 87 || !i.Display {
		t.Fatal(i, ok)
	}
	for _, s := range []string{"", "FVT", "FVT car fw=1", "ESP-ROM:esp32s3-20210327"} {
		if _, ok := parseInfo(s); ok {
			t.Error(s)
		}
	}
}

func TestFirmwareInside(t *testing.T) {
	for _, kind := range []string{Transmitter, Lamp, Matrix} {
		f, err := LoadFirmware(kind)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.parts) != 4 || f.parts[0].offset != 0 || f.parts[3].offset != 0x10000 {
			t.Fatal(kind, len(f.parts))
		}
		speaks, size := kind, byte(4) // 16 MB
		if kind == Matrix {
			speaks, size = Lamp, 2 // 4 MB
		}
		if got := f.parts[0].data[3] >> 4; got != size {
			t.Fatal(kind, "is built for another size of memory:", got)
		}
		if p := f.parts[3].data; p[0] != 0xE9 || !bytes.Contains(p, []byte("FVT "+speaks)) || !bytes.Contains(p, []byte(f.Version)) {
			t.Fatal(kind, "is not the program with its version", f.Version)
		}
		for _, p := range f.parts { // the settings of the device are not touched
			if p.offset < settingsOffset+settingsSize && p.offset+uint32(len(p.data)) > settingsOffset {
				t.Fatal(kind, "goes over the settings", p.offset)
			}
		}
	}
}

// fakePort answers with what the test gives it.
type fakePort struct {
	in  bytes.Buffer
	out bytes.Buffer
	do  func(p *fakePort, b []byte)
}

func (p *fakePort) Read(b []byte) (int, error) {
	if p.in.Len() == 0 {
		time.Sleep(time.Millisecond)
		return 0, nil
	}
	return p.in.Read(b)
}
func (p *fakePort) Write(b []byte) (int, error) { p.out.Write(b); p.do(p, b); return len(b), nil }
func (p *fakePort) Lines(bool, bool) error      { return nil }
func (p *fakePort) Close() error                { return nil }

func TestAsk(t *testing.T) {
	p := &fakePort{do: func(p *fakePort, b []byte) { p.in.WriteString("boot text\r\nFVT tx fw=1 id=A\r\n") }}
	p.in.WriteString("FVT tx fw=old\n") // an answer nobody waited for
	c := Conn{Port: p}
	if i, err := c.Ask("?", time.Second); err != nil || i.FW != "1" {
		t.Fatal(i, err)
	}
	p.do = func(p *fakePort, b []byte) { p.in.WriteString("ERR states\n") }
	if _, err := c.Ask("S 9", time.Second); err == nil || errors.Is(err, ErrSilent) {
		t.Fatal(err)
	}
	p.do = func(p *fakePort, b []byte) {}
	if _, err := c.Ask("?", 30*time.Millisecond); !errors.Is(err, ErrSilent) {
		t.Fatal(err)
	}
}

func TestLoaderPackets(t *testing.T) {
	body := []byte{1, cmdReadReg, 4, 0, 0xC0, 0xDB, 0xDC, 0x01, 0, 0, 0, 0}
	p := &fakePort{}
	p.do = func(p *fakePort, b []byte) {
		p.in.WriteString("text ")
		p.in.Write(slip([]byte{1, 0x77, 0, 0, 0, 0, 0, 0, 0, 0})) // another command
		p.in.Write(slip(body))
	}
	l := &loader{p: p}
	v, _, err := l.command(cmdReadReg, words(1), 0, 0, time.Second)
	if err != nil || v != 0x01DCDBC0 {
		t.Fatalf("%#x %v", v, err)
	}
	body[8], body[9] = 1, 5
	if _, _, err = l.command(cmdReadReg, words(1), 0, 0, time.Second); err == nil {
		t.Fatal("a refusal was taken as good")
	}
}

// With real devices: FVT_PORT=COM5 FVT_KIND=lamp go test -run TestReal -v ./usbtally
func TestReal(t *testing.T) {
	list, err := List()
	t.Log("plugged in:", list, err)
	name, kind := os.Getenv("FVT_PORT"), os.Getenv("FVT_KIND")
	if name == "" {
		t.Skip("no device given")
	}
	start := time.Now()
	var f Firmware
	pick := func(small bool) (_ Firmware, err error) {
		board := kind
		if small && kind == Lamp {
			board = Matrix
		} else if small {
			return f, errors.New("not on this board")
		}
		t.Log("firmware:", board)
		f, err = LoadFirmware(board)
		return f, err
	}
	if err := Flash(name, pick, os.Getenv("FVT_FRESH") != "", func(int) {}); err != nil {
		t.Fatal(err)
	}
	t.Log("written in", time.Since(start).Round(time.Millisecond))
	for i := 0; i < 20; i++ {
		info, err := Probe(name)
		if err == nil {
			t.Logf("answers after %v: %+v", time.Since(start).Round(time.Millisecond), info)
			if info.FW != f.Version || info.Kind != kind {
				t.Fatal("not the new firmware")
			}
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("does not start")
}
