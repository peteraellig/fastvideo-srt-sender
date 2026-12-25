package talkback

import (
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sine(n int, l, r, amp float64) []float32 {
	pcm := make([]float32, 2*n)
	for i := range n {
		pcm[2*i] = float32(amp * math.Sin(2*math.Pi*l*float64(i)/rate))
		pcm[2*i+1] = float32(amp * math.Sin(2*math.Pi*r*float64(i)/rate))
	}
	return pcm
}

// power of one frequency on one side, as amplitude
func tone(pcm []float32, side int, hz float64) float64 {
	var s, c float64
	n := len(pcm) / 2
	for i := range n {
		v := float64(pcm[2*i+side])
		s += v * math.Sin(2*math.Pi*hz*float64(i)/rate)
		c += v * math.Cos(2*math.Pi*hz*float64(i)/rate)
	}
	return 2 * math.Hypot(s, c) / float64(n)
}

func TestOpusKeepsSidesApart(t *testing.T) {
	enc, err := newEncoder(64)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.close()
	dec, err := newDecoder()
	if err != nil {
		t.Fatal(err)
	}
	defer dec.close()
	in := sine(rate, 500, 1300, 0.3)
	var out []float32
	bytes := 0
	for i := 0; i+2*frameSize <= len(in); i += 2 * frameSize {
		p, err := enc.encode(in[i : i+2*frameSize])
		if err != nil {
			t.Fatal(err)
		}
		bytes += len(p)
		pcm, err := dec.decode(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pcm...)
	}
	out = out[rate/5:]
	if l, r := tone(out, 0, 500), tone(out, 1, 1300); l < 0.25 || r < 0.25 {
		t.Errorf("tones lost: %.3f %.3f", l, r)
	}
	if l, r := tone(out, 0, 1300), tone(out, 1, 500); l > 0.02 || r > 0.02 {
		t.Errorf("sides mixed: %.3f %.3f", l, r)
	}
	if k := bytes * 8 / 1000; k > 90 {
		t.Errorf("%d kbit/s for 64", k)
	}
	if pcm, err := dec.decode(nil); err != nil || len(pcm) != 2*frameSize {
		t.Errorf("a lost packet gives %d samples, %v", len(pcm)/2, err)
	}
}

// The clocks of the two sound cards differ and packets come late: level and sound must stay clean.
func TestJitterDrift(t *testing.T) {
	for _, ppm := range []float64{-300, 0, 300} {
		j := newJitter()
		rng := rand.New(rand.NewPCG(1, 2))
		phase := 0.0
		var out []float32
		type packet struct {
			at  float64
			pcm []float32
		}
		var line []packet
		made, arrived := 0.0, 0.0
		for now := 0.0; now < 90; now += 0.01 {
			for made <= now {
				p := make([]float32, 2*frameSize)
				for i := range frameSize {
					v := float32(0.5 * math.Sin(phase))
					p[2*i], p[2*i+1] = v, v
					phase += 2 * math.Pi * 440 / rate
				}
				arrived = max(arrived, made+rng.Float64()*0.02)
				line = append(line, packet{arrived, p})
				made += 0.02 * (1 + ppm/1e6)
			}
			for len(line) > 0 && line[0].at <= now {
				j.write(line[0].pcm)
				line = line[1:]
			}
			block := make([]float32, 960)
			j.read(block)
			out = append(out, block...)
		}
		if j.empty != 0 || j.skipped != 0 {
			t.Errorf("%v ppm: ran empty %d, skipped %d", ppm, j.empty, j.skipped)
		}
		if ms := j.level * 1000 / rate; ms < 45 || ms > 80 {
			t.Errorf("%v ppm: level %.0f ms", ppm, ms)
		}
		// no clicks: the second difference of a 440 Hz sine is small everywhere
		for i := 2 * rate; i+4 < len(out); i += 2 {
			if d := math.Abs(float64(out[i] - 2*out[i+2] + out[i+4])); d > 0.004 {
				t.Fatalf("%v ppm: click at %.3f s (%.4f)", ppm, float64(i)/2/rate, d)
			}
		}
	}
}

func TestJitterGapAndPile(t *testing.T) {
	j := newJitter()
	pcm := sine(frameSize, 440, 440, 0.5)
	block := make([]float32, 960)
	for range 10 {
		j.write(pcm)
		j.read(block)
		j.read(block)
	}
	want := j.want
	for range 30 { // nothing comes for 300 ms
		j.read(block)
	}
	if j.empty != 1 || j.want <= want {
		t.Errorf("gap: empty %d, wanted level %v -> %v", j.empty, want, j.want)
	}
	for range 100 { // and then 2 s at once
		j.write(pcm)
	}
	if ms := j.have() * 1000 / rate; ms > 1000*tooMuch/rate+j.want*1000/rate {
		t.Errorf("the delay stays: %.0f ms", ms)
	}
	for i := range 800 { // the line is good again: the additional delay goes away within 8 s
		if i%2 == 0 {
			j.write(pcm)
		}
		clear(block)
		j.read(block)
	}
	if over := (j.level - j.want) * 1000 / rate; over > 40 {
		t.Errorf("after 8 s still %.0f ms too late", over)
	}
	// A stop on purpose is no fault, and the rest is played.
	j = newJitter()
	j.write(pcm)
	j.ended = true
	clear(block)
	if !j.read(block) || block[200] == 0 {
		t.Error("the rest after the end is not played")
	}
	for range 5 {
		j.read(block)
	}
	if j.empty != 0 {
		t.Error("the end on purpose counts as a fault")
	}
	// An output that is not there must not collect memory.
	for range 5000 {
		j.write(pcm)
	}
	if len(j.buf) > 2*rate {
		t.Errorf("buffer grows to %d", len(j.buf))
	}
}

func TestGate(t *testing.T) {
	var g gate
	run := func(ms int, l, r float64) (peakL, peakR float32) {
		pcm := sine(ms*rate/1000, 300, 300, 1)
		for i := range pcm {
			pcm[i] *= gainOf([]float64{l, r}[i&1])
		}
		g.process(pcm, -50)
		for i := len(pcm) / 2; i < len(pcm); i += 2 {
			peakL, peakR = max(peakL, abs(pcm[i&^1])), max(peakR, abs(pcm[i|1]))
		}
		return
	}
	if l, r := run(200, -60, -60); l > 1e-6 || r > 1e-6 {
		t.Errorf("noise comes through: %v %v", l, r)
	}
	if l, r := run(50, -30, -60); l < gainOf(-31) || r > 1e-6 {
		t.Errorf("speech left only: %v %v", l, r)
	}
	if !g.open()[0] || g.open()[1] {
		t.Error("display of the gate is wrong")
	}
	if l, _ := run(300, -60, -60); l < gainOf(-61) {
		t.Errorf("closes between words: %v", l)
	}
	run(500, -60, -60)
	if l, _ := run(500, -60, -60); l > 1e-6 {
		t.Errorf("stays open: %v", l)
	}
	pcm := sine(480, 300, 300, 0.0001)
	g.process(pcm, gateOff)
	if pcm[200] == 0 {
		t.Error("switched off it must let everything through")
	}
}

func TestLimiterAndLowCut(t *testing.T) {
	var l limiter
	pcm := sine(rate/2, 440, 440, 5)
	l.process(pcm)
	for _, v := range pcm {
		if abs(v) > limit+1e-3 {
			t.Fatalf("peak %v", v)
		}
	}
	var f lowCut
	low, speech := sine(rate, 20, 20, 0.5), sine(rate, 300, 300, 0.5)
	f.process(low)
	f = lowCut{}
	f.process(speech)
	if a, b := tone(low[rate:], 0, 20), tone(speech[rate:], 0, 300); a > 0.05 || b < 0.45 {
		t.Errorf("20 Hz %.3f, 300 Hz %.3f", a, b)
	}
}

func TestChoose(t *testing.T) {
	list := []Device{{"a", "Line (UMC202)"}, {"b", "Mikrofon (3- Logitech H390)"}, {"c", "Mikrofon (Realtek)"}}
	for want, i := range map[Device]int{
		{"b", "x"}:                             1,
		{"old", "Line (UMC202)"}:               0,
		{"old", "Mikrofon (Logitech H390)"}:    1,
		{"old", "Mikrofon (2- Logitech H390)"}: 1,
		{"old", "Mikrofon (H390)"}:             -1,
		{}:                                     -1,
	} {
		if got := choose(list, want); got != i {
			t.Errorf("%v: %d, want %d", want, got, i)
		}
	}
}

// Two engines without sound cards: sound, mute, several studios, settings.
func TestEngines(t *testing.T) {
	dir := t.TempDir()
	write := func(p string, b []byte) error { return os.WriteFile(p, b, 0o600) }
	var room *Engine
	studio := New(Options{Path: filepath.Join(dir, "s.json"), Write: write, Ready: func() bool { return true },
		Send: func(b []byte) bool { room.Receive(7, b); return true }})
	room = New(Options{Path: filepath.Join(dir, "r.json"), Gate: true, Write: write, Ready: func() bool { return false },
		Send: func([]byte) bool { return false }})
	room.cfg.Out = Device{Name: "test"}
	enc, err := newEncoder(64)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.close()
	var gain float32
	var heard []float32
	all := sine(rate, 500, 1300, 0.3)
	for i := 0; i < len(all); i += 960 {
		studio.record(enc, append([]float32{}, all[i:i+960]...))
		out := make([]float32, 960)
		room.fill(out, &gain)
		heard = append(heard, out...)
	}
	heard = heard[rate:]
	// Short windows: the buffer plays up to 0.5 % faster or slower, over a second the phase would run away.
	var l, r float64
	const window = 2 * rate / 50
	for i := 0; i+window <= len(heard); i += window {
		l += tone(heard[i:i+window], 0, 500) * window / float64(len(heard))
		r += tone(heard[i:i+window], 1, 1300) * window / float64(len(heard))
	}
	if l < 0.25 || r < 0.25 {
		t.Errorf("not heard: %.3f %.3f", l, r)
	}
	if st := room.Status(); !st.Talking || !st.Open[0] || st.Empty != 0 {
		t.Errorf("status %+v", st)
	}
	studio.cfg.Muted = true
	studio.record(enc, append([]float32{}, all[:960]...))
	for range 30 {
		room.fill(make([]float32, 960), &gain)
	}
	if st := room.Status(); st.Talking || st.Empty != 0 {
		t.Errorf("after mute: %+v", st)
	}
	room.sources[7].at = time.Now().Add(-time.Minute)
	room.fill(make([]float32, 960), &gain)
	if len(room.sources) != 0 {
		t.Error("the studio that is gone stays")
	}

	bad := studio.Config()
	bad.Kbps = 16
	if studio.Update(func(c *Config) { *c = bad }) == nil {
		t.Error("16 kbit/s accepted")
	}
	good := studio.Config()
	good.Kbps, good.InDB = 128, 6
	if err := studio.Update(func(c *Config) { *c = good }); err != nil {
		t.Fatal(err)
	}
	if again := New(studio.o); again.Config() != good {
		t.Errorf("read back %+v", again.Config())
	}

	// Buttons: at once, saved later; the time limit closes the microphone unless another command came.
	studio.Mic(func(bool) bool { return true }, 60*time.Millisecond)
	if studio.Config().Muted {
		t.Error("the microphone is not open")
	}
	time.Sleep(150 * time.Millisecond)
	if !studio.Config().Muted {
		t.Error("the time limit does not close the microphone")
	}
	studio.Mic(func(bool) bool { return true }, 60*time.Millisecond)
	studio.Mic(func(open bool) bool { return open }, 0)
	time.Sleep(150 * time.Millisecond)
	if studio.Config().Muted {
		t.Error("an old time limit closes the microphone")
	}
	studio.Listen(func(on bool, db float64) (bool, float64) { return !on, db + 100 })
	if c := studio.Config(); !c.ListenOff || c.OutDB != 20 {
		t.Errorf("listen: %+v", c)
	}
	studio.Stop() // writes what is still waiting
	if again := New(studio.o); again.Config() != studio.Config() {
		t.Errorf("buttons not saved: %+v", again.Config())
	}
	os.WriteFile(filepath.Join(dir, "s.json"), []byte("{broken"), 0o600)
	if again := New(studio.o); again.Active() {
		t.Error("damaged file used")
	}
}

// With the names of a virtual cable (its playback and its recording side) this sends sound through real devices.
func TestRealDevice(t *testing.T) {
	name := os.Getenv("TALKBACK_CABLE")
	if name == "" {
		t.Skip("TALKBACK_CABLE is not set")
	}
	in, out, err := Devices()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("inputs %v", in)
	t.Logf("outputs %v", out)
	quit, done := make(chan struct{}), make(chan error, 2)
	pos := 0
	go func() {
		done <- playback(Device{Name: name}, quit, func() {}, func(pcm []float32) {
			for i := range len(pcm) / 2 {
				pcm[2*i] = float32(0.2 * math.Sin(2*math.Pi*500*float64(pos)/rate))
				pcm[2*i+1] = float32(0.2 * math.Sin(2*math.Pi*1300*float64(pos)/rate))
				pos++
			}
		})
	}()
	var heard []float32
	go func() {
		done <- capture(Device{Name: name}, quit, func() {}, func(pcm []float32) { heard = append(heard, pcm...) })
	}()
	time.Sleep(3 * time.Second)
	close(quit)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(heard) < 4*rate {
		t.Fatalf("only %d samples", len(heard)/2)
	}
	heard = heard[len(heard)-2*rate:]
	l, r, x := tone(heard, 0, 500), tone(heard, 1, 1300), tone(heard, 0, 1300)
	t.Logf("left %.3f, right %.3f, right on left %.4f", l, r, x)
	if l < 0.15 || r < 0.15 || x > 0.01 {
		t.Error("the sound did not come through")
	}
	if err := capture(Device{Name: "does not exist"}, make(chan struct{}), func() {}, nil); err != errNoDevice {
		t.Errorf("missing device: %v", err)
	}
}
