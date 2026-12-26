package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	webview2 "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/pkg/edge"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

func TestReopenDue(t *testing.T) {
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.Local) }
	for _, c := range []struct {
		name      string
		cfg       reopenConfig
		last, now time.Time
		want      bool
	}{
		{"off", reopenConfig{false, "00:00"}, at(1, 23, 0), at(2, 0, 1), false},
		{"midnight", reopenConfig{true, "00:00"}, at(1, 23, 59), at(2, 0, 0), true},
		{"not yet", reopenConfig{true, "03:30"}, at(1, 23, 59), at(2, 3, 29), false},
		{"done today", reopenConfig{true, "03:30"}, at(2, 3, 30), at(2, 9, 0), false},
		{"over midnight", reopenConfig{true, "23:59"}, at(1, 23, 0), at(2, 0, 5), true},
		{"set after the time", reopenConfig{true, "03:30"}, at(2, 9, 0), at(2, 23, 0), false},
		{"next day", reopenConfig{true, "03:30"}, at(2, 3, 30), at(3, 3, 30), true},
	} {
		if got := reopenDue(c.cfg, c.last, c.now); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestReopenSetting(t *testing.T) {
	w := &windowReopen{path: filepath.Join(t.TempDir(), "window.json")}
	for _, bad := range []string{"", "24:00", "7:00", "12:60", "abc"} {
		if w.set(reopenConfig{true, bad}) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if err := w.set(reopenConfig{true, "04:15"}); err != nil {
		t.Fatal(err)
	}
	r := &windowReopen{}
	r.start(filepath.Dir(w.path))
	if r.cfg != (reopenConfig{true, "04:15"}) {
		t.Errorf("read back %+v", r.cfg)
	}
	if r.request("test") != errNoWindow {
		t.Error("there is no window here")
	}
}

// browserThread prepares this thread for the browser, as the library does for the main thread.
func browserThread(t *testing.T) {
	if v, err := webviewloader.GetInstalledVersion(); err != nil || v == "" {
		t.Skip("no WebView2 runtime")
	}
	runtime.LockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && !errors.Is(err, syscall.Errno(1)) {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.CoUninitialize(); runtime.UnlockOSThread() })
}

func hiddenWindow(dir string) webview2.WebView {
	return webview2.NewWithOptions(webview2.WebViewOptions{DataPath: dir, WindowOptions: webview2.WindowOptions{Title: "test", Width: 400, Height: 300, Hidden: true}})
}

// A browser made in an invisible window must be told to draw, otherwise the window stays white (1.0.13, 2026-12-26).
func TestBrowserDrawsAfterHiddenStart(t *testing.T) {
	browserThread(t)
	dir, err := os.MkdirTemp("", "browser-test")
	if err != nil {
		t.Fatal(err)
	}
	w := hiddenWindow(dir)
	if w == nil {
		t.Fatal("the browser does not start")
	}
	if err := w.ShowBrowser(); err != nil {
		t.Error(err)
	}
	if !w.BrowserVisible() {
		t.Error("the browser does not draw, the window would be white")
	}
	browsers := browserProcesses()
	w.Destroy()
	w.Run()
	waitGone(browsers)
	os.RemoveAll(dir)
}

// When Windows reports that the browser cannot start, the library must notice it: it used to crash, and the streams with it.
// The answer is given by hand here, a real failing browser would open a message on the screen.
func TestBrowserStartFails(t *testing.T) {
	const eFail = 0x80004005
	c := edge.NewChromium()
	c.EnvironmentCompleted(eFail, nil)
	c.CreateCoreWebView2ControllerCompleted(eFail, nil)
	if c.GetController() != nil || c.Visible() || c.Show() == nil {
		t.Error("a browser that did not start counts as started")
	}
	c.Close() // must not crash either
}
