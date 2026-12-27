package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Engine owns the configuration, the media processes (one per used input) and the SRT callers (one per tile).
type Engine struct {
	mu         sync.Mutex
	cfg        Config
	cfgPath    string
	probe      *Probe
	probeErr   string
	probing    bool
	sdi        []SDIDevice
	sdiErr     string
	omt        []string // OMT sources found by the last search
	omtErr     string
	ndi        []string // NDI sources found by the last search (0.2.7)
	ndiErr     string   // e.g. NDI runtime not installed
	speechErr  string                   // last Piper failure (guarded by speechMu)
	media      map[string]*mediaProcess // by source
	mediaSig   map[string]string        // arguments the running process was started with, without its tiles
	stopping   stopList                 // SRT connections that are ending in the background
	ending     stopList                 // the same for media processes
	senders    [4]*Sender
	sendTo     [4]atomic.Pointer[Sender]       // read by deliver without e.mu (a media process may be stopped while e.mu is held)
	keyTo      [4]atomic.Pointer[mediaProcess] // media process of each send tile, for key picture requests (keyreq.go)
	tileErr    [4]string                       // why a switched-on tile does not run (no encoder, no host ...)
	encoder    [4]string                       // encoder the tile uses
	recv       *Receiver
	recvMedia  *mediaProcess
	recvQuiet  recvQuiet // under mu
	recvSig    string // arguments the receive process was started with
	recvErr    string
	sys        *sysMonitor
	prodStored *Production // the current production as stored, nil without one
	tallyKick  chan struct{} // the tally or the tiles have changed (nditally.go)
}

func newEngine(cfg Config, path string) *Engine {
	return &Engine{cfg: cfg, cfgPath: path, media: map[string]*mediaProcess{}, mediaSig: map[string]string{}, probing: true, tallyKick: make(chan struct{}, 1)}
}

// start checks the encoders first (nothing else may use them during the check), then starts the tiles.
func (e *Engine) start() {
	e.sys = startSysMonitor()
	e.mu.Lock()
	e.rememberProductionLocked()
	e.mu.Unlock()
	go e.refreshOMT() // own goroutine: the search takes up to 3 s and must not delay the encoder check
	go e.refreshNDI()
	go func() {
		e.refreshSDI()
		t0 := time.Now()
		var p Probe
		err := runJSON(&p, 3*time.Minute, "--probe")
		e.mu.Lock()
		e.probing = false
		if err != nil {
			e.probeErr = err.Error()
			log.Printf("encoder check failed: %v", err)
		} else {
			explainProbe(&p, adapters())
			e.probe = &p
			for _, x := range p.Encoders {
				log.Printf("encoder %s: open=%v cbr=%v %d kbit/s sessions=%d usable=%v %s", x.Name, x.Open, x.CBR, x.Kbps, x.Sessions, x.Usable, x.Error)
			}
			log.Printf("encoder check done in %s", time.Since(t0).Round(100*time.Millisecond))
		}
		e.applyLocked()
		e.mu.Unlock()
	}()
}

func (e *Engine) refreshSDI() {
	var list []SDIDevice
	err := runJSON(&list, 20*time.Second, "--list-sdi")
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.sdiErr = err.Error()
		return
	}
	e.sdi, e.sdiErr = list, ""
}

// refreshOMT asks the media process for the OMT sources on the network (up to 3 s).
func (e *Engine) refreshOMT() {
	var list []string
	err := runJSON(&list, 15*time.Second, "--list-omt")
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.omtErr = err.Error()
		return
	}
	e.omt, e.omtErr = list, ""
}

// refreshNDI asks the media process for the NDI sources (up to 3 s). Without the NDI runtime the error says where
// to get it, and the list stays empty.
func (e *Engine) refreshNDI() {
	var list []string
	err := runJSON(&list, 15*time.Second, "--list-ndi")
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.ndi, e.ndiErr = nil, strings.TrimPrefix(err.Error(), "exit status 1 ERROR ")
		return
	}
	e.ndi, e.ndiErr = list, ""
}

func (e *Engine) stopAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, s := range e.senders {
		if s != nil {
			e.stopping.add(s.stop)
			e.senders[i] = nil
			e.sendTo[i].Store(nil)
		}
	}
	for src, m := range e.media {
		e.ending.add(m.stop)
		delete(e.media, src)
		delete(e.mediaSig, src)
	}
	e.stopReceiverLocked()
	e.stopping.wait()
	e.ending.wait()
}

func (e *Engine) stopReceiverLocked() {
	if e.recv != nil {
		e.stopping.add(e.recv.stop)
		e.recv = nil
	}
	if e.recvMedia != nil {
		e.ending.add(e.recvMedia.stop)
		e.recvMedia = nil
	}
}

// decoderList turns the decoder setting into the candidates the media process tries in order.
func (e *Engine) decoderList(setting string) string {
	usable := map[string]bool{}
	if e.probe != nil {
		for _, d := range e.probe.Decoders {
			usable[d.Name] = d.OK
		}
	}
	switch setting {
	case "nvidia":
		return "cuda,software"
	case "d3d11":
		return "d3d11va,software"
	case "intel":
		return "qsv,software"
	case "software":
		return "software"
	}
	// qsv before d3d11va (0.2.5): on Intel Arc the d3d11va picture took 11-13 ms to download from the GPU, the qsv one 5 ms.
	var l []string
	for _, n := range []string{"cuda", "qsv", "d3d11va"} {
		if usable[n] {
			l = append(l, n)
		}
	}
	return strings.Join(append(l, "software"), ",")
}

// applyReceiverLocked starts or stops the receiving tile: SRT caller plus the media process that decodes.
func (e *Engine) applyReceiverLocked() {
	r := e.cfg.Receiver
	e.recvErr = ""
	run := r.On
	if run && r.Host == "" {
		e.recvErr = "no SRT host set"
		run = false
	}
	args := []string{"--receive", "--decoder", e.decoderList(r.Decoder)}
	switch {
	case r.Output == "omt" || r.Output == "ndi": // either OMT or NDI, never both (NDI compresses on the CPU)
		name := r.OmtName
		if name == "" {
			name = "FastVideo Sender"
		}
		args = append(args, "--out", r.Output, "--omt-name", name)
	case validSDI(r.Output):
		args = append(args, "--out", r.Output)
		// A port a switched-on tile captures cannot play out as well.
		for _, t := range e.cfg.Tiles {
			if t.On && t.Source == r.Output {
				args = args[:3]
				e.recvErr = "SDI " + strings.TrimPrefix(r.Output, "sdi:") + " is the input of a send tile; choose another output port"
				break
			}
		}
	}
	if r.Sound != "" && r.Sound != "all" {
		args = append(args, "--sound", r.Sound)
	}
	sig := strings.Join(args, " ")
	if e.recvMedia != nil && (!run || sig != e.recvSig) {
		e.stopReceiverLocked() // the caller feeds this process, so it goes with it
	}
	if e.recv != nil && (!run || e.recv.cfg != r) {
		e.stopping.add(e.recv.stop)
		e.recv = nil
	}
	if !run {
		return
	}
	if e.recvMedia == nil {
		e.recvMedia = startMedia("recv", args, nil, nil, e.ending.settled())
		e.recvSig = sig
	}
	if e.recv == nil {
		e.recv = newReceiver(r, e.recvMedia.feed, e.recvMedia.keyEvents, e.stopping.settled())
	}
}

func (e *Engine) activeCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, t := range e.cfg.Tiles {
		if t.On {
			n++
		}
	}
	return n
}

func flag01(b bool) int {
	if b {
		return 1
	}
	return 0
}

// applyLocked brings processes and callers in line with the configuration. Tiles are switched in the running media
// process of their input (setStreams), so the other tiles on it go on undisturbed.
func (e *Engine) applyLocked() {
	if e.probing {
		return
	}
	want := map[string]map[int]string{} // media key (source, or chart:N) -> --stream text by tile number
	chart := map[string][]string{} // chart:N -> --chart-* arguments
	for i := range e.cfg.Tiles {
		t := e.cfg.Tiles[i]
		e.tileErr[i], e.encoder[i] = "", ""
		if !t.On {
			continue
		}
		if t.Host == "" {
			e.tileErr[i] = "no SRT host set"
			continue
		}
		enc, err := e.probe.resolve(t.Codec, t.Backend)
		if err != nil {
			e.tileErr[i] = err.Error()
			continue
		}
		e.encoder[i] = enc
		w, h := 0, t.Resolution
		if h > 0 {
			w = h * 16 / 9
			w -= w % 2
		}
		key := e.mediaKey(i)
		if t.Source == "chart" {
			chart[key] = e.chartArgs(i)
		}
		if want[key] == nil {
			want[key] = map[int]string{}
		}
		want[key][i+1] = fmt.Sprintf("ch=%d,enc=%s,w=%d,h=%d,kbps=%d,audio=%s,abitrate=%d,preset=%s,cbr=%d,ir=%d,key=%d,vbv=%d", i+1, enc, w, h, t.Kbps, soundArgument(t.Sound), t.AudioKbps, t.nvencPreset(), flag01(t.CBR), flag01(isRefresh(t.Keyframes)), keySeconds(t.Keyframes), bufferMs(t.Keyframes))
	}
	// callers
	for i := range e.cfg.Tiles {
		t := e.cfg.Tiles[i]
		run := t.On && e.tileErr[i] == ""
		s := e.senders[i]
		if s != nil && (!run || s.cfg.Host != t.Host || s.cfg.Port != t.Port || s.cfg.StreamID != t.StreamID || s.cfg.Passphrase != t.Passphrase || s.cfg.KeyLen != t.KeyLen || s.cfg.LatencyMs != t.LatencyMs || s.cfg.CBR != t.CBR || transportRate(s.cfg) != transportRate(t)) {
			e.stopping.add(s.stop)
			e.senders[i] = nil
		}
		if run && e.senders[i] == nil {
			e.senders[i] = newSender(i, t, e.keyFunc(i), e.stopping.settled())
		}
		e.sendTo[i].Store(e.senders[i])
	}
	// media processes; the signature of a test chart process holds its format and text too
	sigOf := func(src string) string { return strings.Join(chart[src], "\x1f") }
	for src, m := range e.media {
		if len(want[src]) == 0 || sigOf(src) != e.mediaSig[src] {
			e.ending.add(m.stop)
			delete(e.media, src)
			delete(e.mediaSig, src)
		}
	}
	for src, specs := range want {
		if m, ok := e.media[src]; ok {
			m.setStreams(specs)
			continue
		}
		args := []string{"--send", "--source", src}
		if strings.HasPrefix(src, "chart:") {
			args = append([]string{"--send", "--source", "chart"}, chart[src]...)
		}
		e.media[src] = startMedia(src, args, specs, e.deliver, e.ending.settled())
		e.mediaSig[src] = sigOf(src)
	}
	for i := range e.keyTo {
		var m *mediaProcess
		if i < len(e.cfg.Tiles) && e.cfg.Tiles[i].On && e.tileErr[i] == "" {
			m = e.media[e.mediaKey(i)]
		}
		e.keyTo[i].Store(m)
	}
	e.applyReceiverLocked()
	e.tallyChanged()
}

// deliver hands TS bytes from a media process to the caller of that tile.
func (e *Engine) deliver(ch int, b []byte) {
	if ch < 1 || ch > 4 {
		return
	}
	if s := e.sendTo[ch-1].Load(); s != nil {
		s.write(b)
	}
}

func (e *Engine) setTile(i int, t TileConfig) error {
	if err := t.validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t.On = e.cfg.Tiles[i].On
	e.cfg.Tiles[i] = t
	e.applyLocked()
	return saveConfig(e.cfgPath, e.cfg)
}

func (e *Engine) switchTile(i int, on bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if on && e.cfg.Tiles[i].Host == "" {
		return errors.New("set the SRT host first")
	}
	e.cfg.Tiles[i].On = on
	e.applyLocked()
	return saveConfig(e.cfgPath, e.cfg)
}

func (e *Engine) setReceiver(r ReceiverConfig) error {
	if err := r.validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r.On = e.cfg.Receiver.On
	e.cfg.Receiver = r
	e.applyLocked()
	return saveConfig(e.cfgPath, e.cfg)
}

func (e *Engine) switchReceiver(on bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if on && e.cfg.Receiver.Host == "" {
		return errors.New("set the SRT host first")
	}
	e.cfg.Receiver.On = on
	e.applyLocked()
	return saveConfig(e.cfgPath, e.cfg)
}

// Preview is one picture for the interface; index 0..3 are the send tiles, 4 is the receiver.
type Preview struct {
	Index int    `json:"i"`
	Seq   uint64 `json:"seq"`
	JPEG  []byte `json:"jpg"` // base64 in the answer
	// sound peaks of each channel since the picture before (dBFS, -100 = silent), so the bars move with the picture
	Levels json.RawMessage `json:"levels,omitempty"`
}

// newPreviews returns the pictures that are newer than what the interface has.
func (e *Engine) newPreviews(have [5]uint64) []Preview {
	e.mu.Lock()
	var from [5]*mediaProcess
	for i := range e.cfg.Tiles {
		from[i] = e.media[e.mediaKey(i)]
	}
	from[4] = e.recvMedia
	e.mu.Unlock()
	list := []Preview{}
	for i, m := range from {
		if m == nil {
			continue
		}
		if jpeg, seq, levels := m.picture(); jpeg != nil && seq != have[i] {
			list = append(list, Preview{i, seq, jpeg, levels})
		}
	}
	return list
}

// ---- state for the interface ----

type mediaStatus struct {
	Source     string  `json:"source"`
	Name       string  `json:"name"`
	Signal     bool    `json:"signal"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	RateN      int     `json:"rate_n"`
	RateD      int     `json:"rate_d"`
	Interlaced bool    `json:"interlaced"`
	FPS        float64 `json:"fps"`
	Levels     []int   `json:"levels"` // peak of each input sound channel in dBFS, -100 = silent
	Tiles      []struct {
		Ch       int     `json:"ch"`
		Enc      string  `json:"enc"`
		Out      string  `json:"out"`
		Frames   uint64  `json:"frames"`
		Dropped  uint64  `json:"dropped"`
		EncodeMs float64 `json:"encode_ms"`
		PrepMs   float64 `json:"prepare_ms"`
		Path     string  `json:"path"`
		Start    uint64  `json:"start_drops"`
		Settled  bool    `json:"settled"`
		Bytes    uint64  `json:"bytes"`
		Error    string  `json:"error"`
	} `json:"tiles"`
}

type TileState struct {
	Index   int        `json:"index"`
	Config  TileConfig `json:"config"`
	Encoder string     `json:"encoder"`
	Error   string     `json:"error"`
	SRT     *SendStats `json:"srt"`
	Input   any        `json:"input"`
	Media   any        `json:"media"`
	Preview bool       `json:"preview"`
}

// RecvState is the receiving tile as the interface sees it.
type RecvState struct {
	On      bool       `json:"on"`
	Error   string     `json:"error"`
	SRT     *RecvStats `json:"srt"`
	Media   any        `json:"media"` // status of the decoder process (signal, size, decoder ...)
	Preview bool       `json:"preview"`
	// what the tile shows: back to 0 after a minute without a new one (quietCount); the counters in SRT and Media go on
	ShownErrors uint64 `json:"shown_errors"`
	ShownDrops  uint64 `json:"shown_drops"`
}

// recvQuiet holds what a receiving tile shows as "Decode errors" and "SRT drops".
type recvQuiet struct{ errors, drops quietCount }

func (q *recvQuiet) show(rs *RecvState, media json.RawMessage, tile int) {
	now := time.Now()
	var m struct {
		Errors uint64 `json:"errors"`
	}
	if media != nil && json.Unmarshal(media, &m) == nil {
		rs.ShownErrors = q.errors.shown(m.Errors, now, "decode errors", tile)
	}
	if rs.SRT != nil {
		rs.ShownDrops = q.drops.shown(rs.SRT.Drops, now, "SRT drops", tile)
	}
}

// resetNetDrops: the double click on "Net drops" of a send tile.
func (e *Engine) resetNetDrops(i int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.senders[i]; s != nil {
		s.drops.reset()
	}
	return nil
}

type State struct {
	DefaultHost string          `json:"default_host"`
	DefaultPort int             `json:"default_port"`
	DefaultLat  int             `json:"default_latency"`
	Production  ProductionState `json:"production"`
	RecvPass    bool            `json:"has_recv_passphrase"`
	PreviewFPS  float64         `json:"preview_fps"`
	Sys         *SysStats       `json:"sys"`
	Recv        RecvState       `json:"recv"`
	Version     string          `json:"version"`
	SRTVersion  string          `json:"srt_version"` // loaded libsrt, e.g. "1.5.7"
	Probing     bool            `json:"probing"`
	ProbeErr    string          `json:"probe_error"`
	Probe       *Probe          `json:"probe"`
	SDI         []SDIDevice     `json:"sdi"`
	SDIErr      string          `json:"sdi_error"`
	OMT         []string        `json:"omt"`
	OMTErr      string          `json:"omt_error"`
	NDI         []string        `json:"ndi"`
	NDIErr      string          `json:"ndi_error"`
	ChartFormat string          `json:"chart_format"` // test chart of all tiles
	ChartSpeech bool            `json:"chart_speech"` // announcement before the tone
	SpeechErr   string          `json:"speech_error"`
	ChartSets   []ChartSet      `json:"chart_sets"`
	Tiles       []TileState     `json:"tiles"`
	Receiver    ReceiverConfig  `json:"receiver"`
}

func (e *Engine) state() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := State{Version: version, SRTVersion: srtVersionText(), Probing: e.probing, ProbeErr: e.probeErr, Probe: e.probe, SDI: e.sdi, SDIErr: e.sdiErr, OMT: e.omt, OMTErr: e.omtErr, NDI: e.ndi, NDIErr: e.ndiErr, ChartFormat: e.cfg.ChartFormat, ChartSpeech: !e.cfg.ChartNoSpeech, SpeechErr: e.speechError(), ChartSets: e.cfg.ChartSets, Receiver: e.cfg.Receiver}
	for i, t := range e.cfg.Tiles {
		ts := TileState{Index: i, Config: t, Encoder: e.encoder[i], Error: e.tileErr[i]}
		ts.Config.Passphrase = ""
		if s := e.senders[i]; s != nil {
			ts.SRT = s.snapshot()
		}
		if m := e.media[e.mediaKey(i)]; m != nil {
			raw, jpeg, merr := m.snapshot()
			ts.Preview = jpeg != nil
			var ms mediaStatus
			if raw != nil && json.Unmarshal(raw, &ms) == nil {
				ts.Input = map[string]any{"name": ms.Name, "signal": ms.Signal, "width": ms.Width, "height": ms.Height, "rate_n": ms.RateN, "rate_d": ms.RateD, "interlaced": ms.Interlaced, "fps": ms.FPS, "levels": ms.Levels}
				for _, x := range ms.Tiles {
					if x.Ch == i+1 {
						ts.Media = x
						if x.Error != "" && ts.Error == "" {
							ts.Error = x.Error
						}
						if h := m.hang.Load(); h != nil && ts.Error == "" && h.tileStuck(i+1) {
							ts.Error = "the encoder of this tile hangs; stop and start the tile"
						}
					}
				}
			} else if merr != "" && t.On && ts.Error == "" {
				ts.Error = merr
			}
		}
		st.Tiles = append(st.Tiles, ts)
	}
	st.Sys = e.sys.current.Load()
	st.PreviewFPS = e.cfg.PreviewFPS
	st.DefaultHost, st.DefaultPort, st.DefaultLat = e.cfg.DefaultHost, e.cfg.DefaultPort, e.cfg.DefaultLatency
	st.Production = e.productionStateLocked()
	st.RecvPass = e.cfg.Receiver.Passphrase != ""
	st.Receiver.Passphrase = ""
	st.Recv = RecvState{On: e.cfg.Receiver.On, Error: e.recvErr}
	if e.recv != nil {
		st.Recv.SRT = e.recv.stats.Load()
	}
	if e.recvMedia != nil {
		raw, jpeg, merr := e.recvMedia.snapshot()
		st.Recv.Preview = jpeg != nil
		if raw != nil {
			st.Recv.Media = raw
		} else if merr != "" {
			st.Recv.Error = merr
		}
		e.recvQuiet.show(&st.Recv, raw, 0)
	}
	return st
}

// hasPassphrase tells the interface whether a passphrase is stored, without sending it out.
func (e *Engine) hasPassphrase(i int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.Tiles[i].Passphrase != ""
}

// tileConfig returns the stored configuration including the passphrase (for keeping it on save).
func (e *Engine) tileConfig(i int) TileConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.Tiles[i]
}

// isRefresh: intra refresh instead of periodic key pictures. At 4K 20 Mbit/s the refresh stripe wanders visibly down
// the picture once per second (Peter 2026-12-03), so it is no longer the standard.
func isRefresh(keyframes string) bool {
	return keyframes == "refresh"
}

// keyFunc: how send tile i asks its media process for a key picture (keyreq.go). Reads keyTo without e.mu, so a
// sender may call it while the engine stops it.
func (e *Engine) keyFunc(i int) func() {
	return func() {
		if m := e.keyTo[i].Load(); m != nil {
			m.feed([]byte(fmt.Sprintf("key %d\n", i+1)))
		}
	}
}

// keySeconds: seconds between key pictures (with intra refresh 0 = only at the start; -1 = only at the start and
// on request).
func keySeconds(keyframes string) int {
	switch keyframes {
	case "", "request":
		return -1
	case "refresh":
		return 0
	case "key1":
		return 1
	}
	return 2
}

// bufferMs: rate buffer in ms. The key picture modes get 1 s so a key picture is not squeezed; intra refresh keeps
// 100 ms (lowest latency).
func bufferMs(keyframes string) int {
	switch keyframes {
	case "key1", "key2":
		return 1000
	case "", "request":
		return 200 // no periodic key picture: the pictures stay alike, 200 ms is enough (measured 2026-12-03)
	}
	return 100
}
