package main

// General setup: productions from and to other folders, and the switches of tally and talkback.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProductionFiles(t *testing.T) {
	dir, stick := t.TempDir(), t.TempDir()
	e := newEngine(defaultConfig(), filepath.Join(dir, "config.json"))
	if name, listed, err := e.saveProductionAs(filepath.Join(strings.ToUpper(e.productionDir()), "Abend.json")); err != nil || !listed || name != "Abend" || e.cfg.Production != "Abend" {
		t.Fatal("save as in the own folder:", name, listed, err, e.cfg.Production)
	}
	if st := e.productionStateLocked(); st.Changed {
		t.Error("changed right after saving")
	}
	e.cfg.DefaultPort = 9123
	if name, listed, err := e.saveProductionAs(filepath.Join(stick, "Gala")); err != nil || listed || name != "Gala" || e.cfg.Production != "Abend" {
		t.Fatal("save as on a stick:", name, listed, err, e.cfg.Production)
	}
	if st := e.productionStateLocked(); len(st.List) != 1 || !st.Changed {
		t.Fatalf("a file on the stick changed the list: %+v", st)
	}
	never := func(string) bool { t.Error("asked without need"); return false }
	if name, err := e.importProduction(filepath.Join(stick, "Gala.json"), never); err != nil || name != "Gala" || e.cfg.Production != "Abend" {
		t.Fatal("import:", name, err)
	}
	if st := e.productionStateLocked(); len(st.List) != 2 {
		t.Fatalf("not in the list: %+v", st)
	}
	stored := filepath.Join(e.productionDir(), "Gala.json")
	os.WriteFile(stored, []byte("own"), 0o600)
	if name, err := e.importProduction(filepath.Join(stick, "Gala.json"), func(string) bool { return false }); err != nil || name != "" {
		t.Fatal("not replaced:", name, err)
	}
	if b, _ := os.ReadFile(stored); string(b) != "own" {
		t.Fatal("replaced without permission")
	}
	if _, err := e.importProduction(filepath.Join(stick, "Gala.json"), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if p, err := readProduction(stored); err != nil || p.DefaultPort != 9123 {
		t.Fatal("replaced:", p.DefaultPort, err)
	}
	other := filepath.Join(stick, "other.json")
	for _, content := range []string{`{}`, `{"tiles":[]}`, `[1]`, `no json`} {
		os.WriteFile(other, []byte(content), 0o600)
		if _, err := e.importProduction(other, never); err == nil {
			t.Errorf("imported: %s", content)
		}
	}
	if _, err := e.importProduction(stored, never); err == nil {
		t.Error("imported a file of the list onto itself")
	}

	mux := http.NewServeMux()
	productionDialogs(mux, e, func(save bool, title, start string) (string, error) {
		if save && start != "Abend.json" {
			t.Error("save as starts at", start)
		}
		return "", nil
	}, never)
	for _, p := range []string{"/api/import-production", "/api/save-production-as"} {
		r := httptest.NewRequest("POST", p, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		if mux.ServeHTTP(w, r); w.Code != 200 || !strings.Contains(w.Body.String(), `"path":""`) {
			t.Error("cancelled:", p, w.Code, w.Body)
		}
	}
}

func TestSwitches(t *testing.T) {
	dir := t.TempDir()
	link := "srtdata://127.0.0.1:1/?key=k&fp=" + strings.Repeat("ab", 32)
	tallyOff := func(file string) bool {
		p := filepath.Join(dir, "tally.json")
		os.Remove(p)
		if file != "" {
			os.WriteFile(p, []byte(file), 0o600)
		}
		return newStudioTally(p).config().Off
	}
	if !tallyOff("") || !tallyOff(`{"link":""}`) || tallyOff(`{"link":"`+link+`"}`) || !tallyOff(`{"link":"`+link+`","off":true}`) || tallyOff(`{"link":"","off":false}`) {
		t.Error("tally: wrong switch after reading the file")
	}
	talkActive := func(file string) (off, active bool) {
		p := filepath.Join(dir, "talkback.json")
		os.Remove(p)
		if file != "" {
			os.WriteFile(p, []byte(file), 0o600)
		}
		r := newTalkRoom(p, "", nil)
		return r.eng.Config().Off, r.eng.Active()
	}
	const base = `"channels":"lr","gate_db":-90,"kbps":64`
	for _, c := range []struct {
		file        string
		off, active bool
	}{{"", true, false}, {`{` + base + `}`, true, false}, {`{"in":{"id":"x","name":"y"},` + base + `}`, false, true},
		{`{"in":{"id":"x","name":"y"},"off":true,` + base + `}`, true, false}} {
		if off, active := talkActive(c.file); off != c.off || active != c.active {
			t.Errorf("talkback %q: off %v active %v", c.file, off, active)
		}
	}

	// Switched off there is no connection, the link stays and the talkback keeps it.
	s := newStudioTally(filepath.Join(dir, "t.json"))
	s.start()
	defer s.stop()
	given := ""
	s.onLink = func(l string) { given = l }
	running := func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.link != nil }
	change := func(f func(*TallyConfig)) {
		if err := s.update(func(c *TallyConfig) error { f(c); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	change(func(c *TallyConfig) { c.Link = link })
	if running() || given != link {
		t.Error("switched off, but connects; or the talkback did not get the link")
	}
	given = "same"
	change(func(c *TallyConfig) { c.Off = false })
	if !running() {
		t.Error("switched on, but no connection")
	}
	change(func(c *TallyConfig) { c.Off = true })
	if running() || s.config().Link != link || given != "same" {
		t.Error("switching off must end the connection only")
	}
}

func TestEventLog(t *testing.T) {
	e := &eventLog{}
	for i := range eventLimit + 20 {
		e.add(strings.Repeat("x", i+1))
	}
	e.add("same")
	e.add("same")
	list := e.all()
	if len(list) != eventLimit || list[len(list)-1].Times != 2 || list[len(list)-2].Times != 1 {
		t.Error(len(list), list[len(list)-1])
	}
}

// Switching the tally off puts the lamps out, and nothing switches them on again.
func TestSwitchOffLamps(t *testing.T) {
	got := make(chan string, 100)
	lamps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.URL.RawQuery }))
	defer lamps.Close()
	s := newStudioTally(filepath.Join(t.TempDir(), "t.json"))
	s.cfg = TallyConfig{Link: "srtdata://127.0.0.1:1/?key=k&fp=" + strings.Repeat("ab", 32), LampAddr: strings.TrimPrefix(lamps.URL, "http://"), Lamps: [4]int{1, 2, 3, 4}}
	s.start()
	defer s.stop()
	s.mu.Lock()
	s.got, s.valid, s.states, s.present = true, true, [4]byte{2, 1, 0, 0}, time.Now()
	s.mu.Unlock()
	s.poke()
	if q := <-got; !strings.Contains(q, "pgm=1") {
		t.Fatal(q)
	}
	for !s.state().LampOK { // the answer has been noted
		time.Sleep(time.Millisecond)
	}
	if err := s.update(func(c *TallyConfig) error { c.Off = true; return nil }); err != nil {
		t.Fatal(err)
	}
	last := ""
	for len(got) > 0 {
		last = <-got
	}
	if last != "off=1,2,3,4" {
		t.Error("the lamps were not put out:", last)
	}
	time.Sleep(1200 * time.Millisecond) // more than one round of lampLoop
	if len(got) > 0 {
		t.Error("switched off, but still sends:", <-got)
	}
}
