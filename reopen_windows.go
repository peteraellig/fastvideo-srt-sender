package main

// The program window, and closing and opening it again while the program goes on (Peter, 2026-12-26: for weeks of
// operation the browser behind the window can start fresh, by hand or every day at a set time). Picture and sound do not
// run in the window, so nothing is interrupted. The time is kept in window.json next to config.json: it belongs to this
// PC, not to a production.
// This file is the same in fastvideo_receiver, fastvideo_sender_libsrt and srt_bridge.

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"
)

var (
	procGetWindowRect   = user32.NewProc("GetWindowRect")
	procGetPlacement    = user32.NewProc("GetWindowPlacement")
	procSetPlacement    = user32.NewProc("SetWindowPlacement")
	procGetWindow       = user32.NewProc("GetWindow")
	procGetWindowLong   = user32.NewProc("GetWindowLongPtrW")
	procIsVisible       = user32.NewProc("IsWindowVisible")
	procIsEnabled       = user32.NewProc("IsWindowEnabled")
	procIsWindow        = user32.NewProc("IsWindow")
	procPostMessage     = user32.NewProc("PostMessageW")
	procGetForeground   = user32.NewProc("GetForegroundWindow")
	procSetForeground   = user32.NewProc("SetForegroundWindow")
	procGetLastInput    = user32.NewProc("GetLastInputInfo")
	procAsyncKeyState   = user32.NewProc("GetAsyncKeyState")
	procTickCount       = syscall.NewLazyDLL("kernel32.dll").NewProc("GetTickCount")
	errNoWindow         = errors.New("this program runs without a window")
	errWindowBusy       = errors.New("another window of the program is open: close it first")
	errNoWebView        = errors.New("the Microsoft Edge WebView2 runtime does not answer: the window stays as it is")
	errReopenRunning    = errors.New("the window is being opened again already")
	errReopenTimeFormat = errors.New("the time must be HH:MM")
)

// windowSpec is what differs between the programs.
type windowSpec struct {
	title         string
	folder        string // in %LOCALAPPDATA%, holds the browser data
	width, height int
	hwnd          *atomic.Uintptr         // the owner of file windows and messages
	mayClose      func(hwnd uintptr) bool // asks when connections are active
	noWindow      string                  // message when the window does not open at the start
}

type reopenConfig struct {
	Daily bool   `json:"daily"`
	Time  string `json:"time"` // HH:MM, local time
}

type windowReopen struct {
	mu      sync.Mutex
	path    string
	cfg     reopenConfig
	last    time.Time // up to here the daily time is done
	hwnd    atomic.Uintptr
	running atomic.Bool // the window is closing for a reopening, not for the end of the program
}

var reopen = &windowReopen{cfg: reopenConfig{Time: "00:00"}}

// start reads the setting and looks after the daily time.
func (w *windowReopen) start(dir string) {
	w.mu.Lock()
	w.path, w.last = filepath.Join(dir, "window.json"), time.Now()
	if b, err := os.ReadFile(w.path); err == nil {
		var c reopenConfig
		if err := json.Unmarshal(b, &c); err != nil {
			log.Printf("window.json cannot be read, the window is not opened again daily: %v", err)
		} else if _, err := time.Parse("15:04", c.Time); err == nil {
			w.cfg = c
		}
	}
	w.mu.Unlock()
	go func() {
		for range time.Tick(10 * time.Second) {
			w.check(time.Now())
		}
	}()
}

// reopenDue: is there a daily time in (last, now]?
func reopenDue(c reopenConfig, last, now time.Time) bool {
	t, err := time.Parse("15:04", c.Time)
	if !c.Daily || err != nil {
		return false
	}
	for _, day := range []int{0, -1} { // yesterday too: the time was just before midnight and somebody was working
		at := time.Date(now.Year(), now.Month(), now.Day()+day, t.Hour(), t.Minute(), 0, 0, now.Location())
		if at.After(last) && !at.After(now) {
			return true
		}
	}
	return false
}

func (w *windowReopen) check(now time.Time) {
	w.mu.Lock()
	due := reopenDue(w.cfg, w.last, now)
	w.mu.Unlock()
	if !due || w.hwnd.Load() == 0 || operatorActive(w.hwnd.Load()) {
		return // somebody works in the window: it is tried again every 10 s
	}
	if err := w.request("daily time"); err != nil {
		if !errors.Is(err, errWindowBusy) {
			log.Printf("window not opened again: %v", err)
			w.done(now) // not every 10 s for a whole day
		}
		return
	}
	w.done(now)
}

func (w *windowReopen) done(now time.Time) { w.mu.Lock(); w.last = now; w.mu.Unlock() }

// operatorActive: this window is in front and mouse or keyboard were used in the last minute, or a mouse button is held.
func operatorActive(hwnd uintptr) bool {
	if f, _, _ := procGetForeground.Call(); f != hwnd {
		return false
	}
	for _, button := range []uintptr{1, 2} {
		if s, _, _ := procAsyncKeyState.Call(button); s&0x8000 != 0 {
			return true
		}
	}
	info := struct{ size, tick uint32 }{size: 8}
	if ok, _, _ := procGetLastInput.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		return false
	}
	now, _, _ := procTickCount.Call()
	return uint32(now)-info.tick < 60_000
}

// request closes the window; runProgramWindow opens it again.
func (w *windowReopen) request(why string) error {
	h := w.hwnd.Load()
	if h == 0 {
		if w.running.Load() {
			return errReopenRunning
		}
		return errNoWindow
	}
	// A file window or a question of the program is open: Windows would close it together with this window.
	if on, _, _ := procIsEnabled.Call(h); on == 0 {
		return errWindowBusy
	}
	// Asked before anything is closed: without the runtime there would be no window afterwards.
	if v, err := webviewloader.GetInstalledVersion(); err != nil || v == "" {
		return errNoWebView
	}
	if !w.running.CompareAndSwap(false, true) {
		return errReopenRunning
	}
	log.Printf("window closes and opens again (%s), the program goes on", why)
	const wmClose = 0x0010
	if ok, _, _ := procPostMessage.Call(h, wmClose, 0, 0); ok == 0 {
		w.running.Store(false)
		return errNoWindow
	}
	return nil
}

func (w *windowReopen) set(c reopenConfig) error {
	if _, err := time.Parse("15:04", c.Time); err != nil || len(c.Time) != 5 {
		return errReopenTimeFormat
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	w.mu.Lock()
	defer w.mu.Unlock()
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, w.path); err != nil {
		return err
	}
	w.cfg, w.last = c, time.Now() // a time that is over for today counts from tomorrow
	return nil
}

func (w *windowReopen) handlers(mux *http.ServeMux, answer func(http.ResponseWriter, *http.Request, error)) {
	mux.HandleFunc("GET /api/window", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		c := w.cfg
		w.mu.Unlock()
		writeJSON(rw, map[string]any{"daily": c.Daily, "time": c.Time, "open": w.hwnd.Load() != 0})
	})
	mux.HandleFunc("PUT /api/window", sameOrigin(func(rw http.ResponseWriter, r *http.Request) {
		var c reopenConfig
		if readBody(rw, r, &c) {
			answer(rw, r, w.set(c))
		}
	}))
	mux.HandleFunc("POST /api/window/reopen", sameOrigin(func(rw http.ResponseWriter, r *http.Request) {
		answer(rw, r, w.request("by hand"))
	}))
}

type winRect struct{ left, top, right, bottom int32 }

type windowPlacement struct {
	length, flags, showCmd uint32
	min, max               [2]int32
	normal                 winRect
}

// windowPlace is where the window was: position, size, maximised or minimised, and what lay above it.
type windowPlace struct {
	placement windowPlacement
	rect      winRect
	above     uintptr // the visible window in front of it, 0 = none
	front     bool
}

func placeOf(h uintptr) windowPlace {
	var p windowPlace
	p.placement.length = uint32(unsafe.Sizeof(p.placement))
	procGetPlacement.Call(h, uintptr(unsafe.Pointer(&p.placement)))
	procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&p.rect)))
	f, _, _ := procGetForeground.Call()
	p.front = f == h
	const gwHwndPrev, gwlExStyle, topmost = 3, ^uintptr(19) /* -20 */, 0x8
	for a, n := h, 0; n < 1000; n++ {
		if a, _, _ = procGetWindow.Call(a, gwHwndPrev); a == 0 {
			break
		}
		visible, _, _ := procIsVisible.Call(a)
		if ex, _, _ := procGetWindowLong.Call(a, gwlExStyle); visible != 0 && ex&topmost == 0 {
			p.above = a
			break
		}
	}
	return p
}

// show puts the new, still invisible window where the old one was, without bringing it in front of other programs
// (on the PC there may be a mixer or a full screen output).
func (p windowPlace) show(h uintptr) {
	const (
		swpNoSize, swpNoMove, swpNoActivate, swpShow = 0x1, 0x2, 0x10, 0x40
		swMinimized, swMaximized, swMinNoActive      = 2, 3, 7
	)
	above := p.above
	if above != 0 {
		if ok, _, _ := procIsWindow.Call(above); ok == 0 {
			above = 0
		}
	}
	switch p.placement.showCmd {
	case swMinimized, swMaximized:
		if p.placement.showCmd == swMinimized {
			p.placement.showCmd = swMinNoActive
		}
		before, _, _ := procGetForeground.Call()
		procSetPlacement.Call(h, uintptr(unsafe.Pointer(&p.placement)))
		if p.placement.showCmd == swMaximized && !p.front {
			procSetWindowPos.Call(h, above, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
			if now, _, _ := procGetForeground.Call(); now == h && before != 0 && before != h {
				procSetForeground.Call(before)
			}
		}
	default: // the real rectangle, so a window snapped to a half of the screen comes back there
		procSetWindowPos.Call(h, above, uintptr(p.rect.left), uintptr(p.rect.top), uintptr(p.rect.right-p.rect.left), uintptr(p.rect.bottom-p.rect.top), swpNoActivate|swpShow)
	}
	if p.front {
		procSetForeground.Call(h)
	}
}

// browserProcesses returns handles of the browser processes this program has started.
func browserProcesses() []syscall.Handle {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	var list []syscall.Handle
	e := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	own := uint32(os.Getpid())
	for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		if e.ParentProcessID == own && syscall.UTF16ToString(e.ExeFile[:]) == "msedgewebview2.exe" {
			if h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_TERMINATE, false, e.ProcessID); err == nil {
				list = append(list, h)
			}
		}
	}
	return list
}

// waitGone waits until the old browser has ended: a new window would otherwise join it and nothing would be fresh.
func waitGone(list []syscall.Handle) {
	end := time.Now().Add(5 * time.Second)
	for _, h := range list {
		left := max(time.Until(end), 0)
		if r, _ := syscall.WaitForSingleObject(h, uint32(left.Milliseconds())); r != syscall.WAIT_OBJECT_0 {
			log.Print("the old browser did not end by itself, it is ended now")
			syscall.TerminateProcess(h, 0)
			syscall.WaitForSingleObject(h, 2000)
		}
		syscall.CloseHandle(h)
	}
}

// runProgramWindow shows the interface and returns when the operator closes the window (the program ends then).
func runProgramWindow(url string, s windowSpec) {
	var oldProc uintptr
	var place windowPlace
	var browsers []syscall.Handle
	newProc := syscall.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
		if msg == wmClose {
			if reopen.running.Load() {
				place, browsers = placeOf(h), browserProcesses()
			} else if !updates.leaving.Load() && !s.mayClose(h) {
				return 0
			}
		}
		r, _, _ := procCallWndProc.Call(oldProc, h, msg, wp, lp)
		return r
	})
	ax, ay, aw, ah := workArea()
	width, height := min(s.width, aw), min(s.height, ah)
	for again := false; ; again = true {
		began := time.Now()
		w := webview2.NewWithOptions(webview2.WebViewOptions{
			DataPath:  filepath.Join(os.Getenv("LOCALAPPDATA"), s.folder, "WebView2"),
			AutoFocus: true,
			WindowOptions: webview2.WindowOptions{
				Title:  s.title,
				IconId: 1, // app.rc
				Width:  uint(width),
				Height: uint(height),
				Center: true,
				Hidden: true,
			},
		})
		if w == nil {
			if !again {
				showError(s.noWindow)
				select {}
			}
			log.Print("the window could not be opened again, next try in 10 s; the program goes on")
			time.Sleep(10 * time.Second)
			continue
		}
		hwnd := uintptr(w.Window())
		oldProc, _, _ = procSetWindowLong.Call(hwnd, gwlpWndProc, newProc)
		w.Navigate(url)
		if again {
			place.show(hwnd)
			log.Printf("window open again after %d ms", time.Since(began).Milliseconds())
		} else {
			// in the middle of the part of the screen the taskbar leaves free
			const swpNoZOrder, swpShow = 0x4, 0x40
			procSetWindowPos.Call(hwnd, 0, uintptr(ax+(aw-width)/2), uintptr(ay+(ah-height)/2), uintptr(width), uintptr(height), swpNoZOrder|swpShow)
			procSetForeground.Call(hwnd)
		}
		// The browser was made in an invisible window and is invisible itself until it is told: the window would stay white.
		if err := w.ShowBrowser(); err != nil {
			log.Printf("the window stays empty: %v", err)
		}
		s.hwnd.Store(hwnd)
		reopen.hwnd.Store(hwnd)
		reopen.running.Store(false)
		w.Run()
		s.hwnd.Store(0)
		reopen.hwnd.Store(0)
		if !reopen.running.Load() {
			return
		}
		waitGone(browsers)
	}
}
