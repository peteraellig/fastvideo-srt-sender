package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.0.16", "1.0.15", true}, {"1.0.10", "1.0.9", true}, {"1.0.9", "1.0.10", false}, {"1.0.15", "1.0.15", false},
		{"1.1", "1.0.15", true}, {"1.0", "1.0.0", false}, {"0.7.01.1", "0.7.01", true}, {"1.0.16", "dev", false}, {"9.x", "1.0.0", false}, {"", "1.0.0", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("%q newer than %q: %v", c.a, c.b, got)
		}
	}
}

// updateServer plays fastvideo.ch and GitHub.
func updateServer(t *testing.T, ver string, setup []byte, sum string) (*updater, *bool) {
	t.Helper()
	t.Setenv("LOCALAPPDATA", t.TempDir())
	online := true
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	oldFile, oldDown := updateFile, updateDownloads
	updateFile, updateDownloads = srv.URL+"/v.json", srv.URL+"/dl/"
	t.Cleanup(func() { updateFile, updateDownloads = oldFile, oldDown })
	mux.HandleFunc("/v.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"format":1,"programs":{"test":{"windows":{"version":%q,"url":%q,"sha256":%q,"size":%d}}}}`, ver, srv.URL+"/dl/setup.exe", sum, len(setup))
	})
	mux.HandleFunc("/dl/setup.exe", func(w http.ResponseWriter, r *http.Request) {
		if !online {
			http.NotFound(w, r)
			return
		}
		w.Write(setup)
	})
	return &updater{program: "test", path: filepath.Join(t.TempDir(), "update.json"), client: srv.Client(), cfg: updateConfig{Ask: true}}, &online
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestUpdateQuestion(t *testing.T) {
	if !updateVersionFormat.MatchString(version) {
		t.Skip("this build has no version number")
	}
	setup := []byte("a setup")
	u, online := updateServer(t, "99.0.0", setup, hexSum(setup))
	*online = false // announced, but not on GitHub yet
	if err := u.check(true); err == nil || u.status(true).Available {
		t.Fatalf("an update that cannot be loaded is shown: %v", err)
	}
	*online = true
	if err := u.check(true); err != nil {
		t.Fatal(err)
	}
	if s := u.status(true); !s.Available || !s.Show || s.Version != "99.0.0" || s.Install {
		t.Fatalf("at the start: %+v", s) // Install: no window in the test
	}
	if s := u.status(false); !s.Available || s.Show || s.Install {
		t.Fatalf("on another PC: %+v", s)
	}
	if err := u.set(updateConfig{Ask: false}); err != nil {
		t.Fatal(err)
	}
	u.check(true)
	if s := u.status(true); !s.Available || s.Show {
		t.Fatalf("question switched off: the note stays, the question does not come: %+v", s)
	}
	u.set(updateConfig{Ask: true})
	u.check(false)
	if s := u.status(true); !s.Available || s.Show {
		t.Fatalf("no question while working: %+v", s)
	}
}

func TestUpdateSameVersion(t *testing.T) {
	u, _ := updateServer(t, "0.0.1", []byte("x"), hexSum([]byte("x")))
	if err := u.check(true); err != nil || u.status(true).Available || !u.status(true).Checked {
		t.Fatalf("an older version is offered: %v", err)
	}
}

func TestUpdateLoad(t *testing.T) {
	setup := []byte(strings.Repeat("setup", 1000))
	u, _ := updateServer(t, "99.0.0", setup, hexSum(setup))
	r := updateRelease{Version: "99.0.0", URL: updateDownloads + "setup.exe", SHA256: hexSum(setup), Size: int64(len(setup))}
	path, err := u.load(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	f, err := lockedOpen(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.WriteFile(path, []byte("other"), 0o600) == nil || os.Remove(path) == nil {
		t.Fatal("the checked setup can be exchanged")
	}
	f.Close()
	r.SHA256 = hexSum([]byte("other"))
	if err := u.run(context.Background(), r); !errors.Is(err, errUpdateDamaged) {
		t.Fatalf("wrong checksum: %v", err)
	}
	r.Size--
	if _, err := u.load(context.Background(), r); !errors.Is(err, errUpdateDamaged) {
		t.Fatalf("wrong size: %v", err)
	}
}

func TestUpdateEntry(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	entry := func(ver, url, sum string, size int) string {
		return fmt.Sprintf(`{"programs":{"bridge":{"windows":{"version":%q,"url":%q,"sha256":%q,"size":%d}}}}`, ver, url, sum, size)
	}
	good := updateDownloads + "srt-bridge/releases/download/v2.0.0/x.exe"
	if r, err := parseUpdate([]byte(entry("2.0.0", good, sum, 5)), "bridge"); err != nil || r == nil {
		t.Fatal(err)
	}
	if r, err := parseUpdate([]byte(entry("2.0.0", good, sum, 5)), "sender"); err != nil || r != nil {
		t.Fatal("entry of another program taken")
	}
	for _, bad := range []string{entry("2.0.0", "https://example.com/x.exe", sum, 5), entry("two", good, sum, 5), entry("2.0.0", good, "ab", 5), entry("2.0.0", good, sum, 0), "<html>"} {
		if _, err := parseUpdate([]byte(bad), "bridge"); err == nil {
			t.Errorf("taken: %s", bad)
		}
	}
}

func TestAtThisPC(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:5": true, "[::1]:5": true, "192.168.1.5:5": false} {
		if atThisPC(&http.Request{RemoteAddr: addr}) != want {
			t.Error(addr)
		}
	}
	if atThisPC(&http.Request{RemoteAddr: "127.0.0.1:5", TLS: &tls.ConnectionState{}}) {
		t.Error("remote access counts as the PC itself")
	}
}
