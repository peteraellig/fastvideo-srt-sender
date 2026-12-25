package main

// Camera lamps without network: a transmitter on USB (Waveshare ESP32-S3-POE-ETH-8DI-8DO) sends the tally by Bluetooth
// Long Range to up to four lamps (Waveshare ESP32-S3-Touch-LCD-3.49 or the small ESP32-S3-Matrix, told apart when writing). Unit 1-4 shows Camera 1-4.
//
// Both are set up here once, plugged in by USB: the firmware is written, and each lamp gets its unit and the radio ID.
// The ID is the number of the first transmitter; one that replaces it takes the ID over, so the lamps stay as they are.
// Many ESP32 devices look the same on USB, so nothing is ever written without a click, and a device that is not the
// transmitter is only opened while the window for the setup is.
//
// The state goes out at every change and each second; without it the transmitter puts all out after 5 s.

import (
	"errors"
	"log"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	"fastvideostreamer/datalink"
	"fastvideostreamer/usbtally"
)

const (
	usbRepeat   = time.Second
	usbTestTime = 3 * time.Second
	usbWatched  = 2 * time.Second // so long after the last question of the page other devices are looked at
)

var chipText = regexp.MustCompile(`^[0-9A-F]{12}$`)

// usbDevice is one ESP32 plugged in, as the page shows it.
type usbDevice struct {
	usbtally.Found
	Kind    string `json:"kind"`   // "tx", "lamp", "" = something else, "?" = not asked yet
	Unit    int    `json:"unit"`   // of a lamp
	Paired  bool   `json:"paired"` // a lamp of this transmitter
	Mine    bool   `json:"mine"`   // the transmitter in use
	Old     bool   `json:"old"`    // the program carries a newer firmware
	Board   string `json:"board"`  // of a lamp
	Battery int    `json:"battery"`
	Error   string `json:"error"`
}

type usbJob struct {
	Chip    string `json:"chip"`
	What    string `json:"what"`
	Percent int    `json:"percent"`
	Running bool   `json:"running"`
	Error   string `json:"error"`
	N       int    `json:"n"` // counts the jobs, so that the page notices a new result
}

type usbLamps struct {
	tally    *studioTally
	firmware map[string]usbtally.Firmware
	list     func() ([]usbtally.Found, error)
	open     func(string) (usbtally.Port, error)
	probe    func(string) (usbtally.Info, error)
	flash    func(string, func(bool) (usbtally.Firmware, error), bool, func(int)) error

	kick chan struct{}
	quit chan struct{}
	end  sync.WaitGroup

	line sync.Mutex // the connection to the transmitter; held as long as something is written to that device
	conn *usbtally.Conn

	asking sync.Mutex // held while a device is asked who it is or set up: a port can be open only once

	mu       sync.Mutex
	plugged  []usbtally.Found
	known    map[string]usbDevice // by chip
	watched  time.Time
	info     usbtally.Info // last answer of the transmitter
	err      string        // why the transmitter is not there
	alive    bool
	job      usbJob
	testUnit int
	testEnd  time.Time
}

func newUSBLamps(t *studioTally) *usbLamps {
	u := &usbLamps{tally: t, firmware: map[string]usbtally.Firmware{}, known: map[string]usbDevice{},
		list: usbtally.List, open: usbtally.Open, probe: usbtally.Probe, flash: usbtally.Flash,
		kick: make(chan struct{}, 1), quit: make(chan struct{})}
	for _, kind := range []string{usbtally.Transmitter, usbtally.Lamp, usbtally.Matrix} {
		f, err := usbtally.LoadFirmware(kind)
		if err != nil {
			log.Printf("tally: %v", err)
		}
		u.firmware[kind] = f
	}
	return u
}

func (u *usbLamps) start() {
	u.end.Add(2)
	go u.sendLoop()
	go u.lookLoop()
}

func (u *usbLamps) stop() {
	close(u.quit)
	u.end.Wait()
	u.line.Lock()
	defer u.line.Unlock()
	u.hangUp()
}

func (u *usbLamps) poke() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// wanted is the line for the transmitter: a digit for each camera, or "----" when there is no tally.
func (u *usbLamps) wanted() string {
	states, valid := u.tally.present4()
	u.mu.Lock()
	unit := 0
	if time.Now().Before(u.testEnd) {
		unit = u.testUnit
	}
	u.mu.Unlock()
	if !valid && unit == 0 {
		return "----"
	}
	b := []byte("0000")
	for i, s := range states {
		if valid && s <= datalink.Program {
			b[i] += s
		}
	}
	if unit > 0 {
		b[unit-1] = '0' + datalink.Program
	}
	return string(b)
}

func (u *usbLamps) sendLoop() {
	defer u.end.Done()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	last, at, tried := "", time.Time{}, time.Time{}
	for {
		select {
		case <-u.quit:
			return
		case <-u.kick:
		case <-t.C:
		}
		if !u.line.TryLock() {
			last = "" // the transmitter is being set up
			continue
		}
		chip := u.tally.config().Transmitter
		if u.conn != nil && u.openChip() != chip {
			u.hangUp()
		}
		if chip != "" && u.conn == nil && time.Since(tried) >= usbRepeat {
			tried = time.Now()
			u.dial(chip)
			last = ""
		}
		if u.conn != nil {
			if s := u.wanted(); s != last || time.Since(at) >= usbRepeat {
				last, at = s, time.Now()
				u.say("S " + s)
			}
		}
		u.line.Unlock()
	}
}

func (u *usbLamps) openChip() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.info.Chip
}

// dial and what follows need u.line.
func (u *usbLamps) dial(chip string) {
	found, err := u.list()
	if err != nil {
		u.result(usbtally.Info{}, err)
		return
	}
	for _, f := range found {
		if f.Chip != chip {
			continue
		}
		p, err := u.open(f.Port)
		if err != nil {
			u.result(usbtally.Info{}, err)
			return
		}
		c := &usbtally.Conn{Port: p}
		i, err := c.Ask("?", 400*time.Millisecond)
		if err == nil && i.Kind != usbtally.Transmitter {
			err = errors.New("the device is no longer a transmitter, set it up again")
		}
		if err != nil {
			c.Close()
			u.result(usbtally.Info{}, err)
			return
		}
		u.conn = c
		i.Chip = chip
		u.result(i, nil)
		log.Printf("tally: transmitter connected at %s, firmware %s", f.Port, i.FW)
		return
	}
	u.result(usbtally.Info{}, errors.New("not plugged in"))
}

func (u *usbLamps) say(line string) {
	var i usbtally.Info
	var err error
	for try := 0; try < 3; try++ {
		if i, err = u.conn.Ask(line, 300*time.Millisecond); err == nil || !errors.Is(err, usbtally.ErrSilent) {
			break
		}
	}
	if err != nil {
		u.result(usbtally.Info{}, err)
		u.hangUp()
		return
	}
	i.Chip = u.openChip()
	u.result(i, nil)
}

func (u *usbLamps) hangUp() {
	if u.conn != nil {
		u.conn.Close()
		u.conn = nil
	}
}

func (u *usbLamps) result(i usbtally.Info, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if text != u.err && err != nil {
		log.Printf("tally: transmitter: %s", text)
	}
	u.info, u.err, u.alive = i, text, err == nil
}

// lookLoop asks the other devices who they are, while the page wants to know.
func (u *usbLamps) lookLoop() {
	defer u.end.Done()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-u.quit:
			return
		case <-t.C:
		}
		u.mu.Lock()
		look := time.Since(u.watched) < usbWatched
		u.mu.Unlock()
		if look {
			u.look()
		}
	}
}

func (u *usbLamps) look() {
	found, err := u.list()
	if err != nil {
		return
	}
	slices.SortFunc(found, func(a, b usbtally.Found) int {
		if a.Port < b.Port {
			return -1
		}
		return 1
	})
	mine := u.tally.config().Transmitter
	u.mu.Lock()
	u.plugged = found
	for chip := range u.known { // pulled out: asked anew the next time
		if !slices.ContainsFunc(found, func(f usbtally.Found) bool { return f.Chip == chip }) {
			delete(u.known, chip)
		}
	}
	var ask []usbtally.Found
	for _, f := range found {
		d, known := u.known[f.Chip]
		if f.Chip != mine && !(u.job.Running && u.job.Chip == f.Chip) && (!known || d.Error != "") {
			ask = append(ask, f)
		}
	}
	u.mu.Unlock()
	for _, f := range ask {
		u.asking.Lock()
		u.mu.Lock()
		taken := u.job.Running && u.job.Chip == f.Chip
		u.mu.Unlock()
		if taken {
			u.asking.Unlock()
			continue
		}
		i, err := u.probe(f.Port)
		u.asking.Unlock()
		d := usbDevice{Found: f, Kind: i.Kind, Unit: i.Unit, Board: i.Board, Battery: i.Battery, Paired: i.ID != "" && i.ID == u.tally.config().RadioID}
		if err != nil && !errors.Is(err, usbtally.ErrSilent) {
			d.Error = err.Error()
		}
		d.Old = i.Kind != "" && i.FW != u.firmware[i.Firmware()].Version
		u.mu.Lock()
		if !(u.job.Running && u.job.Chip == f.Chip) {
			u.known[f.Chip] = d
		}
		u.mu.Unlock()
	}
}

// ---- setup ----

// setUp makes the device the transmitter (unit 0) or a lamp. It goes on in the background, state() tells how far.
func (u *usbLamps) setUp(chip string, unit int) error {
	if unit < 0 || unit > tallyCameras || !chipText.MatchString(chip) {
		return errors.New("bad request")
	}
	cfg := u.tally.config()
	if unit > 0 && cfg.RadioID == "" {
		return errors.New("set up the transmitter first")
	}
	if unit > 0 && chip == cfg.Transmitter {
		return errors.New("this device is the transmitter")
	}
	found, err := u.list()
	if err != nil {
		return err
	}
	at := slices.IndexFunc(found, func(f usbtally.Found) bool { return f.Chip == chip })
	if at < 0 {
		return errors.New("the device is not plugged in any more")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.job.Running {
		return errors.New("another device is just being set up")
	}
	u.job = usbJob{Chip: chip, What: jobName(unit), Running: true, N: u.job.N + 1}
	before := u.known[chip]
	u.end.Add(1)
	go func() {
		defer u.end.Done()
		err := u.work(found[at], unit, before)
		u.mu.Lock()
		defer u.mu.Unlock()
		u.job.Running = false
		delete(u.known, chip)
		if err != nil {
			u.job.Error = err.Error()
			log.Printf("tally: %s %s could not be set up: %v", jobName(unit), found[at].Port, err)
		} else {
			u.job.Percent = 100
			log.Printf("tally: %s at %s set up", jobName(unit), found[at].Port)
		}
	}()
	return nil
}

func jobName(unit int) string {
	if unit == 0 {
		return "transmitter"
	}
	return "unit " + string(rune('0'+unit))
}

func (u *usbLamps) work(f usbtally.Found, unit int, before usbDevice) error {
	u.asking.Lock() // lets a question that is just running come to its end
	defer u.asking.Unlock()
	cfg := u.tally.config()
	kind, id := usbtally.Lamp, cfg.RadioID
	if unit == 0 {
		kind = usbtally.Transmitter
		if id == "" {
			id = f.Chip
			if i, err := u.probe(f.Port); err == nil && i.Kind == usbtally.Transmitter && chipText.MatchString(i.ID) {
				id = i.ID // comes from another PC, its lamps shall go on
			}
		}
	}
	if unit == 0 || f.Chip == cfg.Transmitter {
		u.line.Lock()
		defer u.line.Unlock()
		u.hangUp()
	}
	pick := func(small bool) (usbtally.Firmware, error) {
		switch {
		case unit > 0 && small:
			return u.firmware[usbtally.Matrix], nil
		case small:
			return usbtally.Firmware{}, errors.New("this is a lamp (ESP32-S3-Matrix), it cannot be the transmitter")
		}
		return u.firmware[kind], nil
	}
	err := u.flash(f.Port, pick, true, func(p int) {
		u.mu.Lock()
		u.job.Percent = p
		u.mu.Unlock()
	})
	if err != nil {
		return err
	}
	line := "ID " + id
	if unit > 0 {
		line = "U " + string(rune('0'+unit)) + " " + id
	}
	var i usbtally.Info
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if i, err = u.tell(f.Port, line); err == nil {
			break
		}
		if time.Now().After(end) {
			return errors.New("written, but the device does not start: " + err.Error())
		}
	}
	switch {
	case i.Kind != kind || i.ID != id || unit > 0 && i.Unit != unit:
		return errors.New("the device did not take its settings")
	case unit == 0 && !i.Outputs:
		return errors.New("this device has no outputs: is it the Waveshare ESP32-S3-POE-ETH-8DI-8DO?")
	case unit > 0 && !i.Display:
		return errors.New("this device has no display: is it a Waveshare ESP32-S3-Touch-LCD-3.49 or ESP32-S3-Matrix?")
	}
	if unit > 0 {
		return nil
	}
	return u.tally.update(func(c *TallyConfig) error { c.Transmitter, c.RadioID = f.Chip, id; return nil })
}

func (u *usbLamps) tell(port, line string) (usbtally.Info, error) {
	p, err := u.open(port)
	if err != nil {
		return usbtally.Info{}, err
	}
	c := usbtally.Conn{Port: p}
	defer c.Close()
	return c.Ask(line, 500*time.Millisecond)
}

// test lights a lamp for a moment, to see which camera it is on. Not while that camera is on air.
func (u *usbLamps) test(unit int) error {
	if unit < 1 || unit > tallyCameras {
		return errors.New("bad request")
	}
	if states, valid := u.tally.present4(); valid && states[unit-1] == datalink.Program {
		return errors.New("this camera is on air")
	}
	u.mu.Lock()
	if !u.alive {
		u.mu.Unlock()
		return errors.New("the transmitter is not connected")
	}
	u.testUnit, u.testEnd = unit, time.Now().Add(usbTestTime)
	u.mu.Unlock()
	u.poke()
	return nil
}

// ---- interface ----

type usbState struct {
	Set       bool        `json:"set"` // a transmitter has been set up
	Connected bool        `json:"connected"`
	Radio     bool        `json:"radio"`
	Error     string      `json:"error"`
	Test      int         `json:"test"`
	Devices   []usbDevice `json:"devices"`
	Job       usbJob      `json:"job"`
}

func (u *usbLamps) state() usbState {
	cfg := u.tally.config()
	u.mu.Lock()
	defer u.mu.Unlock()
	st := usbState{Set: cfg.Transmitter != "", Job: u.job, Devices: []usbDevice{}}
	if st.Set {
		st.Connected, st.Radio, st.Error = u.alive, u.info.Radio, u.err
	}
	if time.Now().Before(u.testEnd) {
		st.Test = u.testUnit
	}
	for _, f := range u.plugged {
		d, ok := u.known[f.Chip]
		if !ok {
			d = usbDevice{Kind: "?", Battery: -1}
		}
		d.Found = f
		if f.Chip == cfg.Transmitter {
			d.Mine, d.Kind, d.Error = true, usbtally.Transmitter, u.err
			d.Old = u.alive && u.info.FW != u.firmware[usbtally.Transmitter].Version
		}
		st.Devices = append(st.Devices, d)
	}
	return st
}

func (u *usbLamps) handlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/lamps", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("look") {
			u.mu.Lock()
			u.watched = time.Now()
			u.mu.Unlock()
		}
		writeJSON(w, u.state())
	})
	do := func(work func(chip string, unit int) error) http.HandlerFunc {
		return sameOrigin(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Chip string `json:"chip"`
				Unit int    `json:"unit"` // 0 = transmitter
			}
			if !readBody(w, r, &in) {
				return
			}
			if err := work(in.Chip, in.Unit); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, u.state())
		})
	}
	mux.HandleFunc("POST /api/lamps/setup", do(u.setUp))
	mux.HandleFunc("POST /api/lamps/test", do(func(_ string, unit int) error { return u.test(unit) }))
	mux.HandleFunc("POST /api/lamps/remove", do(func(string, int) error {
		return u.tally.update(func(c *TallyConfig) error { c.Transmitter = ""; return nil }) // the ID stays for the next one
	}))
}
