package talkback

// Sound processing: low cut, gate, limiter, level meter and the buffer in front of the output. All sound is float32,
// 48 kHz, pairs left/right.

import "math"

func gainOf(db float64) float32 { return float32(math.Pow(10, db/20)) }

// coef is the one-pole coefficient for a time constant in seconds.
func coef(seconds float64) float32 { return float32(1 - math.Exp(-1/(seconds*rate))) }

func abs(x float32) float32 {
	if x < 0 {
		return -x
	}
	return x
}

// lowCut is a Butterworth high-pass of 2nd order at 80 Hz: rumble and wind cost bits and open the gate.
type lowCut struct{ z1, z2 [2]float64 }

var lowCutB0, lowCutB1, lowCutA1, lowCutA2 = func() (b0, b1, a1, a2 float64) {
	w := 2 * math.Pi * 80 / rate
	alpha, c := math.Sin(w)/math.Sqrt2, math.Cos(w)
	a0 := 1 + alpha
	return (1 + c) / 2 / a0, -(1 + c) / a0, -2 * c / a0, (1 - alpha) / a0
}()

func (f *lowCut) process(pcm []float32) {
	for i, v := range pcm {
		c, x := i&1, float64(v)
		y := lowCutB0*x + f.z1[c]
		f.z1[c] = lowCutB1*x - lowCutA1*y + f.z2[c]
		f.z2[c] = lowCutB0*x - lowCutA2*y
		pcm[i] = float32(y)
	}
}

// gate mutes each side for itself while nobody speaks there. It opens within 2 ms and closes gateHold after the last
// word; between opening and closing lie 6 dB, so that it does not flutter at the threshold.
type gate struct {
	env, gain [2]float32
	hold      [2]int
}

const (
	gateOff  = -90.0 // threshold at or below: no gate
	gateHold = rate / 2
)

var gateAttack, gateRelease, envAttack, envRelease = coef(0.002), coef(0.060), coef(0.0005), coef(0.020)

func (g *gate) process(pcm []float32, thresholdDB float64) {
	if thresholdDB <= gateOff {
		g.gain = [2]float32{1, 1}
		return
	}
	opens := gainOf(thresholdDB)
	stays := opens / 2
	for i, v := range pcm {
		c, a := i&1, abs(v)
		if a > g.env[c] {
			g.env[c] += envAttack * (a - g.env[c])
		} else {
			g.env[c] += envRelease * (a - g.env[c])
		}
		if g.env[c] >= opens || (g.hold[c] > 0 && g.env[c] >= stays) {
			g.hold[c] = gateHold
		} else if g.hold[c] > 0 {
			g.hold[c]--
		}
		if g.hold[c] > 0 {
			g.gain[c] += gateAttack * (1 - g.gain[c])
		} else {
			g.gain[c] -= gateRelease * g.gain[c]
		}
		pcm[i] = v * g.gain[c]
	}
}

func (g *gate) open() [2]bool { return [2]bool{g.gain[0] > 0.5, g.gain[1] > 0.5} }

// limiter keeps the peaks below full scale; both sides get the same gain.
type limiter struct{ down float32 } // 0 = nothing taken away

const limit = 0.9

var limiterRelease = coef(0.1)

func (l *limiter) process(pcm []float32) {
	for i := 0; i+1 < len(pcm); i += 2 {
		l.down -= limiterRelease * l.down
		if peak := max(abs(pcm[i]), abs(pcm[i+1])); peak*(1-l.down) > limit {
			l.down = 1 - limit/peak
		}
		pcm[i] *= 1 - l.down
		pcm[i+1] *= 1 - l.down
	}
}

// meter shows the peak of each side and falls by 24 dB in a second.
type meter [2]float32

func (m *meter) add(pcm []float32) {
	fall := gainOf(-24 * float64(len(pcm)/2) / rate)
	m[0] *= fall
	m[1] *= fall
	for i, v := range pcm {
		m[i&1] = max(m[i&1], abs(v))
	}
}

func (m meter) db() [2]float64 {
	var out [2]float64
	for i, v := range m {
		out[i] = math.Round(20*math.Log10(max(float64(v), 1e-5))*10) / 10 // -100 = nothing
	}
	return out
}

// jitter is the buffer between the line and the output. The two sound cards never run at exactly the same speed and
// the line delivers unevenly. So it plays a little faster or slower (0.5 % in normal use, nobody hears that) to stay at its
// wanted level. When it runs empty the wanted level goes up; after a quiet time it comes down again.
type jitter struct {
	buf     []float32 // pairs; what has been played is cut off from time to time
	pos     float64   // where playback stands, in pairs
	playing bool
	ended   bool    // the other side has stopped on purpose: running empty is no fault
	want    float64 // wanted level in pairs
	level   float64 // smoothed level
	calm    int     // pairs since the last fault
	fade    float32 // fades in after a pause
	last    [2]float32

	empty, skipped uint64 // faults for the interface
}

const (
	wantMin  = 60 * rate / 1000 // Peter: rather a little later than stuttering, the picture is later still
	wantMax  = 200 * rate / 1000
	wantStep = 20 * rate / 1000
	catchUp  = 25 * rate / 1000  // above the wanted level: play up to 2 % faster
	tooMuch  = 120 * rate / 1000 // above the wanted level: skip
)

func newJitter() *jitter { return &jitter{want: wantMin} }

func (j *jitter) have() float64 { return float64(len(j.buf)/2) - j.pos }

func (j *jitter) write(pcm []float32) {
	if j.pos > rate/4 {
		cut := int(j.pos) - 1 // the interpolation looks one pair back
		j.buf = j.buf[:copy(j.buf, j.buf[2*cut:])]
		j.pos -= float64(cut)
	}
	j.buf = append(j.buf, pcm...)
	j.ended = false
	if over := j.have() - j.want; over > tooMuch {
		j.pos += over
		j.level = j.want
		j.fade = 0
		if j.playing {
			j.skipped++
		}
	}
}

var fadeStep = coef(0.003)

// read adds what is to be played to pcm; false = nothing to play.
func (j *jitter) read(pcm []float32) bool {
	n := len(pcm) / 2
	if !j.playing {
		if j.have() < j.want && !(j.ended && j.have() > 3) {
			j.decay(pcm)
			return false
		}
		j.playing, j.level, j.fade = true, j.have(), 0
	}
	// About one second of smoothing: the level goes up and down by a packet all the time.
	j.level += (j.have() - j.level) * min(1, float64(n)/rate)
	most := 0.005
	if j.level-j.want > catchUp {
		most = 0.02 // after a hang: a little pitch for a few seconds instead of a delay that stays
	}
	step := 1 + min(max((j.level-j.want)/(2*rate), -0.005), most)
	for i := range n {
		k := int(j.pos)
		if (k+2)*2+1 >= len(j.buf) { // empty
			j.playing = false
			if !j.ended {
				j.empty++
				j.want = min(j.want+wantStep, wantMax)
				j.calm = 0
			}
			j.decay(pcm[2*i:])
			return true
		}
		t := float32(j.pos - float64(k))
		j.fade += fadeStep * (1 - j.fade)
		for c := range 2 {
			b := j.buf[k*2+c]
			a, d, e := b, j.buf[(k+1)*2+c], j.buf[(k+2)*2+c]
			if k > 0 {
				a = j.buf[(k-1)*2+c]
			}
			// Catmull-Rom through the four neighbours
			v := j.fade * (b + 0.5*t*(d-a+t*(2*a-5*b+4*d-e+t*(3*(b-d)+e-a))))
			j.last[c] = v
			pcm[2*i+c] += v
		}
		j.pos += step
	}
	if j.calm += n; j.calm > 20*rate {
		j.calm = 0
		j.want = max(j.want-wantStep/2, wantMin)
	}
	return true
}

// decay lets the last sample run out instead of a click.
func (j *jitter) decay(pcm []float32) {
	for i := range pcm {
		c := i & 1
		j.last[c] -= fadeStep * j.last[c]
		if abs(j.last[c]) < 1e-6 {
			j.last[c] = 0
		}
		pcm[i] += j.last[c]
	}
}
