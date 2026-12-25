package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fastvideostreamer/datalink"
)

func TestLampQuery(t *testing.T) {
	for _, c := range []struct {
		lamps  [4]int
		states [4]byte
		want   string
	}{
		{[4]int{1, 2, 3, 4}, [4]byte{0, 2, 1, 0}, "off=1,4&prv=3&pgm=2"},
		{[4]int{9, 0, 11, 12}, [4]byte{2, 2, 0, 0}, "off=11,12&pgm=9"},
		{[4]int{}, [4]byte{2}, ""},
	} {
		if q := lampQuery(c.lamps, c.states); q != c.want {
			t.Errorf("%v %v: %s", c.lamps, c.states, q)
		}
	}
}

// fakeLamps stands in for CameraTally TX and keeps the commands it got.
type fakeLamps struct {
	mu   sync.Mutex
	got  []string
	fail int
}

func (f *fakeLamps) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, p, _ := r.BasicAuth(); u != "peter" || p != "geheim" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.fail > 0 {
		f.fail--
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	f.got = append(f.got, r.URL.Path+"?"+r.URL.RawQuery)
}

func (f *fakeLamps) last() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) == 0 {
		return "", 0
	}
	return f.got[len(f.got)-1], len(f.got)
}

func waitTally(t *testing.T, what string, limit time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("not within %s: %s", limit, what)
}

func TestLamps(t *testing.T) {
	t.Parallel()
	lamps := &fakeLamps{}
	srv := httptest.NewServer(lamps)
	defer srv.Close()
	s := newStudioTally(filepath.Join(t.TempDir(), "tally.json"))
	s.hold = 400 * time.Millisecond
	s.start()
	cfg := s.config()
	cfg.LampAddr, cfg.LampUser, cfg.LampPass = strings.TrimPrefix(srv.URL, "http://"), "peter", "geheim"
	if err := s.set(cfg); err != nil {
		t.Fatal(err)
	}
	tally := func(valid bool, states ...byte) {
		s.frame(datalink.Frame{Type: datalink.Tally, Payload: datalink.EncodeTally(valid, states)})
	}
	is := func(want string) func() bool {
		return func() bool { q, _ := lamps.last(); return q == "/api/tally?"+want }
	}
	tally(false, 0, 0, 0, 0)
	time.Sleep(200 * time.Millisecond)
	if _, n := lamps.last(); n != 0 {
		t.Fatal("CameraTally was switched over before any tally came")
	}
	tally(true, 0, 2, 1, 0)
	waitTally(t, "camera 2 red", time.Second, is("off=1,4&prv=3&pgm=2"))
	_, before := lamps.last()
	for range 20 { // the repeats of the control room are no news for the lamps
		tally(true, 0, 2, 1, 0)
	}
	time.Sleep(100 * time.Millisecond)
	if _, n := lamps.last(); n != before {
		t.Errorf("%d commands for repeats", n-before)
	}
	// Nothing comes any more: the lamps go out by themselves.
	waitTally(t, "lamps off without control room", 2*time.Second, is("off=1,2,3,4"))
	if st := s.state(); st.Valid || !st.LampOK {
		t.Errorf("%+v", st)
	}
	lamps.mu.Lock()
	lamps.fail = 1
	lamps.mu.Unlock()
	tally(true, 2, 0, 0, 0)
	waitTally(t, "tried again after an error", 3*time.Second, func() bool { _, n := lamps.last(); return n >= before+2 })

	cfg.Lamps = [4]int{5, 6, 7, 8}
	if err := s.set(cfg); err != nil {
		t.Fatal(err)
	}
	tally(true, 2, 0, 0, 0)
	waitTally(t, "new lamp numbers", 2*time.Second, is("off=6,7,8&pgm=5"))
	lamps.mu.Lock()
	freed := strings.Contains(strings.Join(lamps.got, " "), "off=1,2,3,4 /api/tally?off=6")
	lamps.mu.Unlock()
	if !freed {
		t.Error("the old lamps were left on")
	}
	s.stop()
	if q, _ := lamps.last(); q != "/api/tally?off=5,6,7,8" {
		t.Errorf("at the end of the program: %s", q)
	}
	cfg.LampPass = "wrong"
	if err := lampCommand(cfg, "off=1"); err == nil || !strings.Contains(err.Error(), "password") {
		t.Errorf("wrong password: %v", err)
	}
}

func TestTallySettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tally.json")
	s := newStudioTally(path)
	s.start()
	mux := http.NewServeMux()
	s.handlers(mux)
	put := func(body string) (int, string) {
		r := httptest.NewRequest("PUT", "/api/tally", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	link := "srtdata://127.0.0.1:1/?key=topsecret&fp=" + strings.Repeat("ab", 32)
	code, body := put(`{"link":"` + link + `","lamp_addr":"http://192.0.2.1/","lamp_user":"a","lamp_pass":"geheim","lamps":[1,2,3,4]}`)
	if code != 200 || strings.Contains(body, "topsecret") || strings.Contains(body, "geheim") || !strings.Contains(body, `"bridge":"127.0.0.1:1"`) {
		t.Fatal(code, body)
	}
	if code, body = put(`{"keep_link":true,"keep_pass":true,"lamp_addr":"192.0.2.1","lamp_user":"a","lamps":[1,2,3,0]}`); code != 200 {
		t.Fatal(code, body)
	}
	for _, bad := range []string{`{"link":"x","lamps":[1,2,3,4]}`, `{"lamp_addr":"a b","lamps":[1,2,3,4]}`, `{"lamp_addr":"x/y","lamps":[1,2,3,4]}`, `{"lamps":[17,2,3,4]}`} {
		if code, _ := put(bad); code != 400 {
			t.Errorf("accepted: %s", bad)
		}
	}
	s.stop()
	if c := newStudioTally(path).config(); c.Link != link || c.LampPass != "geheim" || c.LampAddr != "192.0.2.1" || c.Lamps != [4]int{1, 2, 3, 0} {
		t.Fatal("after a restart the settings differ")
	}
}
