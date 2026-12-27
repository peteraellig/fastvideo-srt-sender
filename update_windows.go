package main

// A newer version is announced by a small file on fastvideo.ch (srt-version.json, written when a setup is built and
// uploaded by hand after the setup is on GitHub). The program looks shortly after its start and then once a day, in the
// background; without internet nothing happens. It asks only at the start and can be told not to; the note on the main
// page stays until the update is installed. Nothing is loaded or installed without a click on the PC itself (1.0.16).
// The setting is in update.json next to config.json.
// This file is the same in fastvideo_receiver, fastvideo_sender_libsrt and srt_bridge.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Variables only so that a test copy can be built with other addresses (-ldflags -X).
var (
	updateFile      = "https://fastvideo.ch/srt-version.json"
	updateDownloads = "https://github.com/peteraellig/" // a setup from anywhere else is not taken
	updateVerb      = "runas"                           // Windows asks for administrator rights
)

var (
	procShellExecute    = syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	errUpdateRunning    = errors.New("the update is running already")
	errUpdateNone       = errors.New("there is no newer version")
	errUpdateHere       = errors.New("an update can only be installed in the window of the program on that PC")
	errUpdateRefused    = errors.New("the Windows confirmation was refused, nothing was installed")
	errUpdateDamaged    = errors.New("the downloaded setup is not the published one, it was deleted")
	updateVersionFormat = regexp.MustCompile(`^\d{1,5}(\.\d{1,5}){1,4}$`)
)

// updateRelease is one entry of srt-version.json: programs -> bridge/sender/receiver -> windows/macos.
type updateRelease struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Notes   string `json:"notes"` // page with the changes
}

type updateConfig struct {
	Ask bool `json:"ask"` // ask at the program start
}

type updateStatus struct {
	Current   string `json:"current"`
	Checked   bool   `json:"checked"` // the file was read in this run
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Notes     string `json:"notes,omitempty"`
	Ask       bool   `json:"ask"`
	Show      bool   `json:"show"`    // put the question now: at the start, once
	Install   bool   `json:"install"` // this page may install: the PC itself, program with a window
	Active    int    `json:"active"`  // running connections an update would stop
	Phase     string `json:"phase"`   // "", "download", "confirm" (Windows asks), "leaving"
	Percent   int    `json:"percent"`
	Error     string `json:"error,omitempty"`
}

type updater struct {
	mu      sync.Mutex
	program string
	path    string
	active  func() int
	client  *http.Client
	cfg     updateConfig
	checked bool
	release *updateRelease // newer than this program
	show    bool
	phase   string
	loaded  int64
	err     string
	cancel  context.CancelFunc
	leaving atomic.Bool // the setup is running: the window closes without a question
}

var updates = &updater{cfg: updateConfig{Ask: true}}

// newer: is version a higher than b? Numbers are compared, not letters: 1.0.10 is newer than 1.0.9.
func newerVersion(a, b string) bool {
	if !updateVersionFormat.MatchString(a) || !updateVersionFormat.MatchString(b) {
		return false
	}
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(x), len(y)); i++ {
		var n, m int
		if i < len(x) {
			n, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			m, _ = strconv.Atoi(y[i])
		}
		if n != m {
			return n > m
		}
	}
	return false
}

// parseUpdate takes the entry of this program out of the file. An entry that is not complete counts as an error.
func parseUpdate(b []byte, program string) (*updateRelease, error) {
	var f struct {
		Programs map[string]map[string]updateRelease `json:"programs"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	r, ok := f.Programs[program]["windows"]
	if !ok {
		return nil, nil
	}
	sum, err := hex.DecodeString(r.SHA256)
	if !updateVersionFormat.MatchString(r.Version) || err != nil || len(sum) != sha256.Size || r.Size < 1 || r.Size > 1<<30 ||
		!strings.HasPrefix(r.URL, updateDownloads) || (r.Notes != "" && !strings.HasPrefix(r.Notes, updateDownloads)) {
		return nil, errors.New("the entry of this program is not valid")
	}
	r.SHA256 = strings.ToLower(r.SHA256)
	return &r, nil
}

func (u *updater) start(dir, program string, active func() int) {
	u.mu.Lock()
	u.program, u.path, u.active = program, filepath.Join(dir, "update.json"), active
	u.client = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || (r.URL.Scheme != "https" && via[0].URL.Scheme == "https") {
			return errors.New("redirect not followed")
		}
		return nil
	}}
	if b, err := os.ReadFile(u.path); err == nil {
		var c updateConfig
		if err := json.Unmarshal(b, &c); err != nil {
			log.Printf("update.json cannot be read: %v", err)
		} else {
			u.cfg = c
		}
	}
	u.mu.Unlock()
	go func() {
		os.RemoveAll(u.folder()) // the setup of the last update
		time.Sleep(5 * time.Second)
		for first := true; ; first = false {
			wait := 24 * time.Hour
			if err := u.check(first); err != nil {
				if first {
					log.Printf("no answer about new versions: %v", err)
				}
				wait = time.Hour
			}
			time.Sleep(wait)
		}
	}()
}

func (u *updater) folder() string {
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "fastvideo-update", u.program)
}

func (u *updater) get(ctx context.Context, method, url string) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "fastvideo-update")
	r.Header.Set("Cache-Control", "no-cache")
	res, err := u.client.Do(r)
	if err == nil && res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("%s: %s", r.URL.Host, res.Status)
	}
	return res, err
}

// check reads the file. atStart: only then the question may come.
func (u *updater) check(atStart bool) error {
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	res, err := u.get(ctx, "GET", updateFile)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	res.Body.Close()
	if err != nil {
		return err
	}
	r, err := parseUpdate(b, u.program)
	if err != nil {
		return err
	}
	if r != nil && !newerVersion(r.Version, version) {
		r = nil
	}
	if r != nil { // the file may be online before the setup is: then it is no update yet
		if res, err = u.get(ctx, "HEAD", r.URL); err != nil {
			return fmt.Errorf("version %s is announced but cannot be loaded: %w", r.Version, err)
		}
		res.Body.Close()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checked = true
	if u.phase != "" {
		return nil // an update is running with the entry read before
	}
	if r != nil && (u.release == nil || u.release.Version != r.Version) {
		log.Printf("version %s is available", r.Version)
	}
	u.release = r
	u.show = atStart && r != nil && u.cfg.Ask
	return nil
}

func (u *updater) set(c updateConfig) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	u.mu.Lock()
	defer u.mu.Unlock()
	tmp := u.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, u.path); err != nil {
		return err
	}
	u.cfg = c
	return nil
}

// atThisPC: the page runs on the PC of the program, not over the remote access of the bridge (HTTPS) or the network.
func atThisPC(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback() && r.TLS == nil
}

func (u *updater) status(here bool) updateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := updateStatus{Current: version, Checked: u.checked, Ask: u.cfg.Ask, Phase: u.phase, Error: u.err}
	if r := u.release; r != nil {
		s.Available, s.Version, s.Size, s.Notes = true, r.Version, r.Size, r.Notes
		s.Install = here && reopen.hwnd.Load() != 0
		s.Show = here && u.show
		s.Percent = int(u.loaded * 100 / r.Size)
	}
	if u.active != nil {
		s.Active = u.active()
	}
	return s
}

// install loads the setup, starts it and ends the program. Until Windows has been told yes, everything goes on running.
func (u *updater) install() error {
	h := reopen.hwnd.Load()
	if h == 0 {
		return errUpdateHere
	}
	if on, _, _ := procIsEnabled.Call(h); on == 0 {
		return errWindowBusy
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.phase != "" {
		return errUpdateRunning
	}
	if u.release == nil {
		return errUpdateNone
	}
	ctx, cancel := context.WithCancel(context.Background())
	u.phase, u.loaded, u.err, u.show, u.cancel = "download", 0, "", false, cancel
	go func() {
		defer cancel()
		err := u.run(ctx, *u.release)
		if err == nil {
			return
		}
		u.mu.Lock()
		u.phase, u.loaded, u.err = "", 0, err.Error()
		if ctx.Err() != nil {
			u.err = "" // stopped by hand
		}
		u.mu.Unlock()
		log.Printf("update not installed: %v", err)
		os.RemoveAll(u.folder())
	}()
	return nil
}

func (u *updater) run(ctx context.Context, r updateRelease) error {
	log.Printf("update to %s: loading %s", r.Version, r.URL)
	path, err := u.load(ctx, r)
	if err != nil {
		return err
	}
	// The file is checked while nobody can change it, and stays so until the setup is started.
	f, err := lockedOpen(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != r.SHA256 {
		return errUpdateDamaged
	}
	u.mu.Lock()
	if ctx.Err() != nil {
		u.mu.Unlock()
		return ctx.Err()
	}
	u.phase = "confirm"
	u.mu.Unlock()
	h := reopen.hwnd.Load()
	verb, _ := syscall.UTF16PtrFromString(updateVerb)
	file, _ := syscall.UTF16PtrFromString(path)
	const swShowNormal = 1
	code, _, _ := procShellExecute.Call(h, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), 0, 0, swShowNormal)
	if code == 5 {
		return errUpdateRefused
	} else if code <= 32 {
		return fmt.Errorf("Windows could not start the setup (code %d)", code)
	}
	log.Printf("setup of version %s is running, the program ends for it", r.Version)
	u.mu.Lock()
	u.phase = "leaving"
	u.mu.Unlock()
	u.leaving.Store(true)
	// If the window is just being opened again, the next one is closed.
	for reopen.running.Load() || reopen.hwnd.Load() == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	procPostMessage.Call(reopen.hwnd.Load(), 0x0010 /* WM_CLOSE */, 0, 0)
	return nil
}

func lockedOpen(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func (u *updater) load(ctx context.Context, r updateRelease) (string, error) {
	dir := u.folder()
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "fastvideo-SRT-"+u.program+"-Setup-"+r.Version+".exe")
	res, err := u.get(ctx, "GET", r.URL)
	if err != nil {
		return "", fmt.Errorf("the setup could not be loaded: %w", err)
	}
	defer res.Body.Close()
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	// A download that stands still for a minute is given up.
	still := time.AfterFunc(time.Minute, func() { res.Body.Close() })
	defer still.Stop()
	n, err := io.Copy(f, io.LimitReader(readerFunc(func(b []byte) (int, error) {
		n, err := res.Body.Read(b)
		if n > 0 {
			still.Reset(time.Minute)
			u.mu.Lock()
			u.loaded = min(u.loaded+int64(n), r.Size)
			u.mu.Unlock()
		}
		return n, err
	}), r.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("the setup could not be loaded: %w", err)
	}
	if n != r.Size {
		return "", errUpdateDamaged
	}
	return path, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

func (u *updater) handlers(mux *http.ServeMux) {
	reply := func(w http.ResponseWriter, r *http.Request, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, u.status(atThisPC(r)))
	}
	mux.HandleFunc("GET /api/update", func(w http.ResponseWriter, r *http.Request) { reply(w, r, nil) })
	mux.HandleFunc("PUT /api/update", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var c updateConfig
		if readBody(w, r, &c) {
			reply(w, r, u.set(c))
		}
	}))
	mux.HandleFunc("POST /api/update/{action}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		if !atThisPC(r) {
			reply(w, r, errUpdateHere)
			return
		}
		switch r.PathValue("action") {
		case "asked": // the question is on the screen; a window opened again does not repeat it
			u.mu.Lock()
			u.show = false
			u.mu.Unlock()
			reply(w, r, nil)
		case "install":
			reply(w, r, u.install())
		case "cancel":
			u.mu.Lock()
			if u.phase == "download" {
				u.cancel()
			}
			u.mu.Unlock()
			reply(w, r, nil)
		default:
			http.NotFound(w, r)
		}
	}))
}
