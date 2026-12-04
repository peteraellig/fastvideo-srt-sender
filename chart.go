package main

// Test chart: the input "chart" of a send tile. The picture (colour bars, grey ramp, moving colour strip, the tile's own
// text, clock, date) and the sound (1 kHz on channels 1+2) are made in the media process. The format is one setting for
// all tiles; the text belongs to each tile, so every tile with the test chart gets a media process of its own
// (key "chart:N"), and a changed text restarts only that tile.

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ChartText is what a tile's test chart shows.
type ChartText struct {
	Title    string `json:"title"`    // the big line, e.g. the name of the line
	Subtitle string `json:"subtitle"` // the second line
	Feed     string `json:"feed"`     // top right, line 1
	Program  string `json:"program"`  // top right, line 2
	Speech   string `json:"speech"`   // spoken before the tone (English voice); empty: title and subtitle
}

// spoken is the text the announcement says.
func (c ChartText) spoken() string {
	if c.Speech != "" {
		return c.Speech
	}
	parts := []string{}
	for _, s := range []string{c.Title, c.Subtitle} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ". ")
}

var chartFormats = map[string]bool{"1080i50": true, "1080p50": true, "1080i59.94": true, "1080p59.94": true, "1080i60": true, "1080p60": true}

const defaultChartFormat = "1080i50"

// defaultChartText: Peter's texts of 2026-11-30 (Send 1), for the other tiles with their camera number.
func defaultChartText(i int) ChartText {
	return ChartText{Title: "Zurich Production", Subtitle: "feed1", Feed: fmt.Sprintf("Camera %d", i+1),
		Speech: fmt.Sprintf("This is the SRT stream from the Kongresshaus Zurich, from Camera %d", i+1)}
}

func (c *ChartText) validate() error {
	for _, f := range []*string{&c.Title, &c.Subtitle, &c.Feed, &c.Program} {
		*f = strings.TrimSpace(*f)
		if utf8.RuneCountInString(*f) > 80 {
			return errors.New("a test chart line has more than 80 characters")
		}
		if strings.IndexFunc(*f, unicode.IsControl) >= 0 {
			return errors.New("a test chart line contains a control character")
		}
	}
	c.Speech = strings.TrimSpace(c.Speech)
	if utf8.RuneCountInString(c.Speech) > 300 {
		return errors.New("the announcement has more than 300 characters")
	}
	if strings.IndexFunc(c.Speech, unicode.IsControl) >= 0 {
		return errors.New("the announcement contains a control character")
	}
	return nil
}

// migrateSource: the former test inputs (720p bars, 1080i bars, black) are now the test chart.
func (t *TileConfig) migrateSource() {
	if t.Source == "test" || t.Source == "testi" || t.Source == "black" {
		t.Source = "chart"
	}
}

// mediaKey is the media process a tile uses: one per SDI/OMT/NDI input (shared by the tiles on it), one per test chart tile.
func (e *Engine) mediaKey(i int) string {
	if e.cfg.Tiles[i].Source == "chart" {
		return fmt.Sprintf("chart:%d", i+1)
	}
	return e.cfg.Tiles[i].Source
}

// chartArgs are the arguments of a test chart process (they are part of its signature: a change restarts it).
// The announcement goes in as a WAV file once it is rendered; until then the chart runs with the tone only and is
// restarted when the file is there (speakLater).
func (e *Engine) chartArgs(i int) []string {
	c := e.cfg.Tiles[i].Chart
	args := []string{"--chart-format", e.cfg.ChartFormat, "--chart-title", c.Title, "--chart-subtitle", c.Subtitle,
		"--chart-feed", c.Feed, "--chart-program", c.Program}
	if e.cfg.ChartNoSpeech {
		return args
	}
	if text := c.spoken(); text != "" {
		if wav := cachedSpeech(text); wav != "" {
			args = append(args, "--chart-speech", wav)
		} else {
			e.speakLater(text)
		}
	}
	// channels 3-16: "This is track N." each in its own loop; only when all 14 are there (one restart, not 14)
	var tracks []string
	for n := 3; n <= chartLastTrack; n++ {
		if wav := cachedSpeech(trackText(n)); wav != "" {
			tracks = append(tracks, "--chart-track", fmt.Sprintf("%d=%s", n, wav))
		} else {
			e.speakLater(trackText(n))
		}
	}
	if len(tracks) == 2*(chartLastTrack-2) {
		args = append(args, tracks...)
	}
	return args
}

// chartLastTrack: channels 3..chartLastTrack of the test chart speak their number (the chart has 16 channels).
const chartLastTrack = 16

// trackText is what channel n (3-16) of the test chart says, followed by 1 s silence, in a loop.
func trackText(n int) string { return fmt.Sprintf("This is track %d.", n) }

// ChartSettings is everything the test chart window saves with its button Save.
type ChartSettings struct {
	Format string       `json:"format"`
	Speech bool         `json:"speech"`
	Tiles  [4]ChartText `json:"tiles"`
}

func (e *Engine) setChart(s ChartSettings) error {
	if !chartFormats[s.Format] {
		return errors.New("unknown test chart format")
	}
	for i := range s.Tiles {
		if err := s.Tiles[i].validate(); err != nil {
			return fmt.Errorf("Send %d: %v", i+1, err)
		}
	}
	// The announcements are rendered first (about 4 s each new one), so a running tile restarts once, with its speech.
	if s.Speech {
		var last error
		texts := []string{}
		for _, c := range s.Tiles {
			if text := c.spoken(); text != "" {
				texts = append(texts, text)
			}
		}
		for n := 3; n <= chartLastTrack; n++ {
			texts = append(texts, trackText(n))
		}
		for _, text := range texts {
			if _, err := renderSpeech(text); err != nil {
				last = err
			}
		}
		e.setSpeechErr(last) // a success clears an earlier failure
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.ChartFormat, e.cfg.ChartNoSpeech = s.Format, !s.Speech
	for i := range s.Tiles {
		e.cfg.Tiles[i].Chart = s.Tiles[i]
	}
	e.applyLocked()
	return saveConfig(e.cfgPath, e.cfg)
}

// ChartSet is a saved set of test chart texts (all four tiles) under a name; loading one only fills the window.
type ChartSet struct {
	Name  string       `json:"name"`
	Tiles [4]ChartText `json:"tiles"`
}

func (s *ChartSet) validate() error {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" || utf8.RuneCountInString(s.Name) > 60 || strings.IndexFunc(s.Name, unicode.IsControl) >= 0 {
		return errors.New("a text set needs a name of 1 to 60 characters")
	}
	for i := range s.Tiles {
		if err := s.Tiles[i].validate(); err != nil {
			return fmt.Errorf("Send %d: %v", i+1, err)
		}
	}
	return nil
}

// saveChartSet stores a set; a set of the same name (case ignored) is replaced. Sorted by name.
func (e *Engine) saveChartSet(s ChartSet) error {
	if err := s.validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sets := []ChartSet{}
	for _, x := range e.cfg.ChartSets {
		if !strings.EqualFold(x.Name, s.Name) {
			sets = append(sets, x)
		}
	}
	if len(sets) >= 200 {
		return errors.New("200 text sets are the most; delete one first")
	}
	sets = append(sets, s)
	sort.Slice(sets, func(a, b int) bool { return strings.ToLower(sets[a].Name) < strings.ToLower(sets[b].Name) })
	e.cfg.ChartSets = sets
	return saveConfig(e.cfgPath, e.cfg)
}

func (e *Engine) deleteChartSet(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	sets := []ChartSet{}
	for _, x := range e.cfg.ChartSets {
		if x.Name != name {
			sets = append(sets, x)
		}
	}
	if len(sets) == len(e.cfg.ChartSets) {
		return errors.New("no text set of this name")
	}
	e.cfg.ChartSets = sets
	return saveConfig(e.cfgPath, e.cfg)
}
