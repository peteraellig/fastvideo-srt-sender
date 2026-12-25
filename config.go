package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// TileConfig is one sending tile: which input, which quality, where to.
type TileConfig struct {
	On         bool      `json:"on"`              // tile sends (the operator pressed Start)
	Name       string    `json:"name"`            // free label shown on the tile
	Source     string    `json:"source"`          // "chart" (test chart), "omt:HOST (name)", "ndi:HOST (name)" or "sdi:1" .. "sdi:8"
	Chart      ChartText `json:"chart"`           // what the test chart of this tile shows
	Codec      string    `json:"codec"`           // "h264" or "hevc"
	Backend    string    `json:"backend"`         // "auto", "nvidia", "intel", "software"
	Preset     string    `json:"preset"`          // NVENC only: "p1" (fastest) .. "p7" (best picture); empty = p4
	Resolution int       `json:"resolution"`      // output height: 0 = as the input, 1080, 720, 540, 360
	Kbps       int       `json:"kbps"`            // video bitrate
	CBR        bool      `json:"cbr"`             // constant stream: encoder CBR and the transport stream padded to a fixed rate (default)
	Keyframes  string    `json:"keyframes"`       // "" or "request" = key picture only at the start and when the receiver asks (default, 0.2 s buffer); "key2" / "key1" = every 2 s / 1 s, 1 s buffer; "refresh" = intra refresh
	Sound      string    `json:"sound"`           // "none", "pair1".."pair4", "mono1".."mono8" (one channel left and right), "all8", "all16"
	AudioKbps  int       `json:"akbps"`           // AAC bitrate of each stereo track
	Audio      int       `json:"audio,omitempty"` // older configurations: pair 1..4, 0 = none
	Host       string    `json:"host"`            // SRT listener (caller mode)
	Port       int       `json:"port"`
	StreamID   string    `json:"streamid"`
	Passphrase string    `json:"passphrase"` // empty or 10..79 characters
	KeyLen     int       `json:"keylen"`     // AES key length with a passphrase: 16, 24 or 32 bytes; 0 (older files) = 16
	LatencyMs  int       `json:"latency"`
	TallyCam   int       `json:"tally_cam"` // camera of the control room whose tally the tile shows: 0 = the number of the tile, 1..4, -1 = none
}

// ReceiverConfig is the receiving tile (caller as well). The media side follows in the next stage.
type ReceiverConfig struct {
	On         bool   `json:"on"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	StreamID   string `json:"streamid"`
	Passphrase string `json:"passphrase"`
	LatencyMs  int    `json:"latency"`
	KeyLen     int    `json:"keylen"`  // the receiver calls too: AES key length with a passphrase, 16/24/32; 0 (older files) = 16
	Decoder    string `json:"decoder"` // "auto", "nvidia", "d3d11", "intel", "software"
	Output     string `json:"output"`  // "sdi:N", "omt", "ndi", "hdmi:N"
	OmtName    string `json:"omt_name"` // name of the OMT or NDI output
	Sound      string `json:"sound"`    // to the output: "all", "pair1".."pair8", "mono1".."mono16" (0.2.8)
}

type Config struct {
	WebAddr string `json:"web_addr"`
	// Default SRT target of the send tiles: "Use default" in a tile's settings takes these over.
	DefaultHost    string         `json:"default_host"`
	DefaultPort    int            `json:"default_port"`
	DefaultLatency int            `json:"default_latency"`      // SRT latency in ms
	PreviewFPS     float64        `json:"preview_fps"`          // preview pictures per second, 0 = off
	ChartFormat    string         `json:"chart_format"`         // test chart of all tiles: "1080i50", "1080p50", "1080i59.94" ...
	ChartNoSpeech  bool           `json:"chart_no_speech"`      // test chart without the spoken announcement (tone only)
	ChartSets      []ChartSet     `json:"chart_sets,omitempty"` // saved test chart texts
	Production     string         `json:"production"`           // name of the production last saved or loaded
	Tiles          [4]TileConfig  `json:"tiles"`
	Receiver       ReceiverConfig `json:"receiver"`
}

// defaultWebAddr: streamer 8890, receiver 8891, sender 8892, so all three run on one PC.
const defaultWebAddr = "127.0.0.1:8892"

func defaultConfig() Config {
	c := Config{WebAddr: defaultWebAddr, PreviewFPS: 25, DefaultPort: 9001, DefaultLatency: 120, ChartFormat: defaultChartFormat}
	for i := range c.Tiles {
		c.Tiles[i] = TileConfig{CBR: true, AudioKbps: 192, Name: fmt.Sprintf("Send %d", i+1), Source: "sdi:1", Chart: defaultChartText(i), Codec: "h264", Backend: "auto",
			Resolution: 0, Kbps: []int{8000, 4000, 2500, 1200}[i], Audio: 1,
			Port: 9001, StreamID: fmt.Sprintf("send%d", i+1), LatencyMs: 200}
	}
	c.Receiver = ReceiverConfig{Name: "Receive", Port: 9001, StreamID: "recv1", LatencyMs: 200, Decoder: "auto", Output: "none", OmtName: "FastVideo Sender", Sound: "all"}
	return c
}

// migrateSound fills the fields older configurations do not have.
// migrateKeyframes: "refresh10" (intra refresh + key picture every 10 s) and "second" (every second, 0.1 s buffer)
// were dropped in 0.2.3 (Peter 2026-12-04: four choices are enough); both become "key2".
func (t *TileConfig) migrateKeyframes() {
	if t.Keyframes == "refresh10" || t.Keyframes == "second" {
		t.Keyframes = "key2"
	}
}

func (t *TileConfig) migrateSound() {
	if t.Sound == "" {
		switch {
		case t.Audio >= 1 && t.Audio <= 4:
			t.Sound = fmt.Sprintf("pair%d", t.Audio)
		default:
			t.Sound = "none"
		}
	}
	t.Audio = 0
	if t.AudioKbps == 0 {
		t.AudioKbps = 192
	}
}

// soundTracks: the stereo tracks of a choice, each as left and right input channel (counted from 0).
func soundTracks(s string) ([][2]int, bool) {
	switch s {
	case "none":
		return nil, true
	case "all8", "all16":
		n := 4
		if s == "all16" {
			n = 8
		}
		l := make([][2]int, n)
		for i := range l {
			l[i] = [2]int{2 * i, 2*i + 1}
		}
		return l, true
	}
	var n int
	if _, err := fmt.Sscanf(s, "pair%d", &n); err == nil && n >= 1 && n <= 4 && s == fmt.Sprintf("pair%d", n) {
		return [][2]int{{2*n - 2, 2*n - 1}}, true
	}
	if _, err := fmt.Sscanf(s, "mono%d", &n); err == nil && n >= 1 && n <= 8 && s == fmt.Sprintf("mono%d", n) {
		return [][2]int{{n - 1, n - 1}}, true
	}
	return nil, false
}

func soundArgument(s string) string {
	tracks, _ := soundTracks(s)
	l := make([]string, len(tracks))
	for i, t := range tracks {
		l[i] = fmt.Sprintf("%d:%d", t[0], t[1])
	}
	return strings.Join(l, "/")
}

func validPreset(s string) bool { return len(s) == 2 && s[0] == 'p' && s[1] >= '1' && s[1] <= '7' }

// nvencPreset: p4 is the standard (Peter's choice); older configurations have no value.
func (t TileConfig) nvencPreset() string {
	if validPreset(t.Preset) {
		return t.Preset
	}
	return "p4"
}

var validResolutions = map[int]bool{0: true, 1080: true, 720: true, 540: true, 360: true}

func (t *TileConfig) validate() error {
	t.Name = strings.TrimSpace(t.Name)
	t.Host = strings.TrimSpace(t.Host)
	t.StreamID = strings.TrimSpace(t.StreamID)
	if len(t.Name) > 40 {
		return errors.New("the name is longer than 40 characters")
	}
	t.migrateSource()
	if t.Source != "chart" && !validSDI(t.Source) && !validOMT(t.Source) && !validNDI(t.Source) {
		return errors.New("unknown input")
	}
	if err := t.Chart.validate(); err != nil {
		return err
	}
	if t.Codec != "h264" && t.Codec != "hevc" {
		return errors.New("codec must be H.264 or H.265")
	}
	switch t.Backend {
	case "auto", "nvidia", "intel", "software":
	default:
		return errors.New("unknown encoder")
	}
	if t.Preset == "" {
		t.Preset = "p4"
	}
	if !validPreset(t.Preset) {
		return errors.New("the NVENC preset must be p1..p7")
	}
	if t.TallyCam < -1 || t.TallyCam > tallyCameras {
		return errors.New("tally: camera 1 to 4, or none")
	}
	if !validResolutions[t.Resolution] {
		return errors.New("unknown resolution")
	}
	if t.Kbps < 300 || t.Kbps > 50000 {
		return errors.New("the bitrate must be between 300 and 50000 kbit/s")
	}
	t.migrateSound()
	t.migrateKeyframes()
	if _, ok := soundTracks(t.Sound); !ok {
		return errors.New("unknown audio choice")
	}
	if t.AudioKbps != 128 && t.AudioKbps != 192 && t.AudioKbps != 256 {
		return errors.New("the audio bitrate must be 128, 192 or 256 kbit/s per stereo track")
	}
	switch t.KeyLen {
	case 0:
		t.KeyLen = 16
	case 16, 24, 32:
	default:
		return errors.New("the key length must be AES-128, AES-192 or AES-256")
	}
	return checkTarget(t.Host, t.Port, t.StreamID, t.Passphrase, t.LatencyMs)
}

func (r *ReceiverConfig) validate() error {
	r.Host = strings.TrimSpace(r.Host)
	r.StreamID = strings.TrimSpace(r.StreamID)
	switch r.Decoder {
	case "":
		r.Decoder = "auto"
	case "auto", "nvidia", "d3d11", "intel", "software":
	default:
		return errors.New("unknown decoder")
	}
	r.OmtName = strings.TrimSpace(r.OmtName)
	if r.OmtName == "" {
		r.OmtName = "FastVideo Sender"
	}
	if len(r.OmtName) > 60 || strings.IndexFunc(r.OmtName, func(c rune) bool { return c < 32 || c > 126 || c == '(' || c == ')' }) >= 0 {
		return errors.New("the OMT/NDI name: up to 60 plain characters without brackets")
	}
	if r.Output != "none" && !validSDI(r.Output) && r.Output != "omt" && r.Output != "ndi" && !strings.HasPrefix(r.Output, "hdmi:") {
		return errors.New("unknown output")
	}
	if r.Sound == "" {
		r.Sound = "all" // older configurations
	}
	if !validRecvSound(r.Sound) {
		return errors.New("unknown audio choice")
	}
	switch r.KeyLen {
	case 0:
		r.KeyLen = 16
	case 16, 24, 32:
	default:
		return errors.New("the key length must be AES-128, AES-192 or AES-256")
	}
	return checkTarget(r.Host, r.Port, r.StreamID, r.Passphrase, r.LatencyMs)
}

// validOMT: "omt:" followed by an OMT address as the discovery lists it ("HOST (name)"), plain characters only.
func validOMT(s string) bool {
	a, ok := strings.CutPrefix(s, "omt:")
	if !ok || strings.TrimSpace(a) == "" || len(a) > 200 {
		return false
	}
	return strings.IndexFunc(a, func(c rune) bool { return c < 32 || c == 127 }) < 0
}

// validNDI: "ndi:" followed by an NDI source name as the search lists it ("HOST (name)"), plain characters only.
func validNDI(s string) bool {
	a, ok := strings.CutPrefix(s, "ndi:")
	if !ok || strings.TrimSpace(a) == "" || len(a) > 200 {
		return false
	}
	return strings.IndexFunc(a, func(c rune) bool { return c < 32 || c == 127 }) < 0
}

// validRecvSound: sound a receiving tile passes to its output (0.2.8): "all", "pair1".."pair8" (stereo group),
// "mono1".."mono16" (that channel left and right).
func validRecvSound(s string) bool {
	if s == "all" {
		return true
	}
	var n int
	if _, err := fmt.Sscanf(s, "pair%d", &n); err == nil && n >= 1 && n <= 8 && s == fmt.Sprintf("pair%d", n) {
		return true
	}
	if _, err := fmt.Sscanf(s, "mono%d", &n); err == nil && n >= 1 && n <= 16 && s == fmt.Sprintf("mono%d", n) {
		return true
	}
	return false
}

func validSDI(s string) bool {
	var n int
	_, err := fmt.Sscanf(s, "sdi:%d", &n)
	return err == nil && n >= 1 && n <= 8 && s == fmt.Sprintf("sdi:%d", n)
}

// checkDefaults: the default listener address may be empty (not set yet).
func checkDefaults(host string, port, latency int) error {
	if host != "" && (strings.ContainsAny(host, " /\\") || len(host) > 253) {
		return errors.New("the default listener IP is not a valid address")
	}
	if port < 1 || port > 65535 {
		return errors.New("the default port must be 1..65535")
	}
	if latency < 20 || latency > 8000 {
		return errors.New("the default latency must be 20..8000 ms")
	}
	return nil
}

func (e *Engine) setDefaults(host string, port, latency int) error {
	host = strings.TrimSpace(host)
	if err := checkDefaults(host, port, latency); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.DefaultHost, e.cfg.DefaultPort, e.cfg.DefaultLatency = host, port, latency
	return saveConfig(e.cfgPath, e.cfg)
}

// checkTarget: an empty host is allowed while the tile is not used; Start refuses it.
func checkTarget(host string, port int, streamID, pass string, latency int) error {
	if host != "" && (strings.ContainsAny(host, " /\\") || len(host) > 253) {
		return errors.New("the host is not a valid address")
	}
	if port < 1 || port > 65535 {
		return errors.New("the port must be 1..65535")
	}
	if len(streamID) > 512 {
		return errors.New("the stream ID is too long")
	}
	if pass != "" && (len(pass) < 10 || len(pass) > 79) {
		return errors.New("the passphrase must have 10..79 characters (or stay empty)")
	}
	if latency < 20 || latency > 8000 {
		return errors.New("the SRT latency must be 20..8000 ms")
	}
	return nil
}

func targetAddr(host string, port int) string { return net.JoinHostPort(host, fmt.Sprint(port)) }

// ---- file ----

var cfgMu sync.Mutex

// firstConfig: the settings of a new installation.
func firstConfig() Config {
	c := defaultConfig()
	for i := range c.Tiles {
		c.Tiles[i].migrateSound()
		c.Tiles[i].migrateKeyframes()
	}
	return c
}

// parseConfig reads the settings file, also one of an older version (loadConfig: safefile.go).
func parseConfig(path string, b []byte) (Config, error) {
	c := defaultConfig()
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}) // a BOM from Notepad
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	// "sound" is empty in the defaults, so an older file keeps its audio pair.
	var raw struct {
		Tiles []map[string]any `json:"tiles"`
	}
	json.Unmarshal(b, &raw)
	for i := range c.Tiles {
		if i < len(raw.Tiles) {
			if _, ok := raw.Tiles[i]["audio"]; !ok && raw.Tiles[i]["sound"] == nil {
				c.Tiles[i].Audio = 1
			}
		}
		c.Tiles[i].migrateSound()
		c.Tiles[i].migrateKeyframes()
		c.Tiles[i].migrateSource()
	}
	if !chartFormats[c.ChartFormat] {
		c.ChartFormat = defaultChartFormat
	}
	// up to 0.1.19 the sender took 8891, the port of the FastVideo receiver: then only one of them could run.
	if c.WebAddr == "127.0.0.1:8891" {
		c.WebAddr = defaultWebAddr
		saveConfig(path, c)
	}
	return c, nil
}

// saveConfig writes atomically: a half written file never replaces a good one (safefile.go).
func saveConfig(path string, c Config) error {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(path), 0o700)
	return writeConfigFile(path, b)
}
