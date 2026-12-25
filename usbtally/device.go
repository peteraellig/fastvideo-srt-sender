// Package usbtally speaks by USB with the tally transmitter and the tally lamps (project cameratally_usb) and writes
// their firmware, which it carries inside.
package usbtally

import (
	"archive/zip"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Found is an ESP32 plugged in. Chip is its number from the factory, 12 hex digits.
type Found struct {
	Port string `json:"port"`
	Chip string `json:"chip"`
}

var ErrBusy = errors.New("another program uses the device")

// Port is a serial port. Read returns 0, nil when nothing comes for a short time.
type Port interface {
	io.ReadWriteCloser
	Lines(dtr, rts bool) error
}

const (
	Transmitter = "tx"
	Lamp        = "lamp"

	Matrix = "matrix" // board of the small lamp with 8x8 LEDs; another firmware, but it speaks like every lamp
)

// Info is what a device with our firmware tells of itself.
type Info struct {
	Kind    string // Transmitter or Lamp
	FW      string
	Board   string // of a lamp: Matrix or another
	Chip    string
	ID      string // the radio ID; a lamp hears only the transmitter with the same one
	Unit    int    // of a lamp, 0 = not set up
	Radio   bool
	Outputs bool
	Display bool
	Battery int
	States  string
}

func parseInfo(line string) (Info, bool) {
	w := strings.Fields(line)
	if len(w) < 2 || w[0] != "FVT" || w[1] != Transmitter && w[1] != Lamp {
		return Info{}, false
	}
	i := Info{Kind: w[1], Battery: -1}
	for _, f := range w[2:] {
		name, value, _ := strings.Cut(f, "=")
		switch name {
		case "fw":
			i.FW = value
		case "board":
			i.Board = value
		case "chip":
			i.Chip = value
		case "id":
			i.ID = value
		case "unit":
			i.Unit, _ = strconv.Atoi(value)
		case "radio":
			i.Radio = value == "1"
		case "outputs":
			i.Outputs = value == "1"
		case "display":
			i.Display = value == "1"
		case "battery":
			i.Battery, _ = strconv.Atoi(value)
		case "states":
			i.States = value
		}
	}
	return i, true
}

// Conn asks and gets answers line by line.
type Conn struct {
	Port
	rest []byte
}

// ErrSilent: the device is there but does not run our firmware (or is still starting).
var ErrSilent = errors.New("the device does not answer")

// Ask sends a line and waits for its answer; other text of the device is passed over.
func (c *Conn) Ask(line string, wait time.Duration) (Info, error) {
	c.rest = nil
	buf := make([]byte, 256)
	for i := 0; i < 20; i++ { // what is left from before
		if n, err := c.Read(buf); err != nil {
			return Info{}, err
		} else if n < len(buf) {
			break
		}
	}
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		return Info{}, err
	}
	for end := time.Now().Add(wait); time.Now().Before(end); {
		n, err := c.Read(buf)
		if err != nil {
			return Info{}, err
		}
		c.rest = append(c.rest, buf[:n]...)
		for {
			at := bytes.IndexByte(c.rest, '\n')
			if at < 0 {
				break
			}
			text := strings.TrimSpace(string(c.rest[:at]))
			c.rest = c.rest[at+1:]
			if i, ok := parseInfo(text); ok {
				return i, nil
			}
			if what, bad := strings.CutPrefix(text, "ERR "); bad {
				return Info{}, fmt.Errorf("the device refused: %s", what)
			}
		}
		if len(c.rest) > 4096 {
			c.rest = nil
		}
	}
	return Info{}, ErrSilent
}

// Firmware gives the kind of firmware the device runs, for LoadFirmware.
func (i Info) Firmware() string {
	if i.Kind == Lamp && i.Board == Matrix {
		return Matrix
	}
	return i.Kind
}

// Probe asks a device who it is.
func Probe(name string) (Info, error) {
	p, err := Open(name)
	if err != nil {
		return Info{}, err
	}
	c := Conn{Port: p}
	defer c.Close()
	for i := 0; ; i++ {
		info, err := c.Ask("?", 300*time.Millisecond)
		if err == nil || !errors.Is(err, ErrSilent) || i == 2 {
			return info, err
		}
	}
}

// ---- firmware ----

//go:embed firmware/*.zip
var firmwareFiles embed.FS

type part struct {
	offset uint32
	data   []byte
}

type Firmware struct {
	Version string
	parts   []part
}

// LoadFirmware reads the package cameratally_usb/build.ps1 has made: version.txt and the parts, named by their place.
// Its kinds are Transmitter, Lamp (the one with the display) and Matrix.
func LoadFirmware(kind string) (Firmware, error) {
	name := map[string]string{Transmitter: "transmitter", Lamp: "lamp", Matrix: "matrix"}[kind]
	b, err := firmwareFiles.ReadFile("firmware/" + name + ".zip")
	if err != nil {
		return Firmware{}, err
	}
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return Firmware{}, err
	}
	var f Firmware
	for _, file := range z.File {
		r, err := file.Open()
		if err != nil {
			return f, err
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return f, err
		}
		if file.Name == "version.txt" {
			f.Version = strings.TrimSpace(string(data))
			continue
		}
		offset, err := strconv.ParseUint(strings.TrimSuffix(file.Name, ".bin"), 16, 32)
		if err != nil {
			return f, fmt.Errorf("firmware %s: %s", kind, file.Name)
		}
		f.parts = append(f.parts, part{uint32(offset), data})
	}
	if f.Version == "" || len(f.parts) == 0 {
		return f, fmt.Errorf("firmware %s is not complete", kind)
	}
	// The program itself last and the start code before it: broken off halfway, nothing old is started by mistake.
	sort.Slice(f.parts, func(a, b int) bool { return f.parts[a].offset < f.parts[b].offset })
	return f, nil
}
