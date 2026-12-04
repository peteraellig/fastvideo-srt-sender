package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFiles embed.FS

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(v); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// sameOrigin keeps other web pages in a browser on this PC from changing anything (as in SRT Bridge).
func sameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next(w, r)
	}
}

func tileIndex(r *http.Request) (int, bool) {
	n, err := strconv.Atoi(r.PathValue("n"))
	return n - 1, err == nil && n >= 1 && n <= 4
}

func answer(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func newWebServer(e *Engine) http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFiles, "web")
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		st := e.state()
		type withPass struct {
			State
			Pass [4]bool `json:"has_passphrase"`
		}
		out := withPass{State: st}
		for i := range out.Pass {
			out.Pass[i] = e.hasPassphrase(i)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("PUT /api/tiles/{n}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		i, ok := tileIndex(r)
		if !ok {
			http.NotFound(w, r)
			return
		}
		var body struct {
			TileConfig
			KeepPassphrase bool `json:"keep_passphrase"`
		}
		body.CBR = true // the standard when a request does not say
		if !readBody(w, r, &body) {
			return
		}
		t := body.TileConfig
		if body.KeepPassphrase {
			t.Passphrase = e.tileConfig(i).Passphrase
		}
		t.Chart = e.tileConfig(i).Chart // the test chart text has its own window (PUT /api/tiles/{n}/chart)
		answer(w, e.setTile(i, t))
	}))
	mux.HandleFunc("POST /api/tiles/{n}/{action}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		i, ok := tileIndex(r)
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch r.PathValue("action") {
		case "start":
			answer(w, e.switchTile(i, true))
		case "stop":
			answer(w, e.switchTile(i, false))
		case "reset-drops":
			answer(w, e.resetNetDrops(i))
		default:
			http.NotFound(w, r)
		}
	}))
	mux.HandleFunc("PUT /api/receiver", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReceiverConfig
			KeepPassphrase bool `json:"keep_passphrase"`
		}
		if !readBody(w, r, &body) {
			return
		}
		rc := body.ReceiverConfig
		if body.KeepPassphrase {
			e.mu.Lock()
			rc.Passphrase = e.cfg.Receiver.Passphrase
			e.mu.Unlock()
		}
		answer(w, e.setReceiver(rc))
	}))
	mux.HandleFunc("POST /api/receiver/{action}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("action") {
		case "start":
			answer(w, e.switchReceiver(true))
		case "stop":
			answer(w, e.switchReceiver(false))
		default:
			http.NotFound(w, r)
		}
	}))
	mux.HandleFunc("PUT /api/defaults", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Host    string `json:"host"`
			Port    int    `json:"port"`
			Latency int    `json:"latency"`
		}
		if !readBody(w, r, &body) {
			return
		}
		answer(w, e.setDefaults(body.Host, body.Port, body.Latency))
	}))
	// test chart: the format for all tiles, the text per tile
	// The window saves everything at once (button Save), so a tile restarts once even when format and text change.
	mux.HandleFunc("PUT /api/chart", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body ChartSettings
		if !readBody(w, r, &body) {
			return
		}
		answer(w, e.setChart(body))
	}))
	// saved text sets: the texts and announcements of all four tiles under a name
	mux.HandleFunc("PUT /api/chart/sets", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body ChartSet
		if !readBody(w, r, &body) {
			return
		}
		answer(w, e.saveChartSet(body))
	}))
	mux.HandleFunc("DELETE /api/chart/sets", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		answer(w, e.deleteChartSet(r.URL.Query().Get("name")))
	}))
	mux.HandleFunc("PUT /api/preview-rate", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FPS float64 `json:"fps"`
		}
		if !readBody(w, r, &body) {
			return
		}
		answer(w, e.setPreviewFPS(body.FPS))
	}))
	mux.HandleFunc("PUT /api/productions/{name}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		answer(w, e.saveProduction(r.PathValue("name")))
	}))
	mux.HandleFunc("POST /api/productions/{name}/load", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		answer(w, e.loadProduction(r.PathValue("name")))
	}))
	mux.HandleFunc("DELETE /api/productions/{name}", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		answer(w, e.deleteProduction(r.PathValue("name")))
	}))
	mux.HandleFunc("POST /api/open-productions", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		dir := e.productionDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			answer(w, err)
			return
		}
		cmd := exec.Command("explorer.exe", dir)
		err := cmd.Start()
		if err == nil {
			go cmd.Wait()
		}
		answer(w, err)
	}))
	mux.HandleFunc("POST /api/sdi/refresh", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		e.refreshSDI()
		answer(w, nil)
	}))
	// Searches the OMT sources again (up to 3 s); the list arrives with the next state.
	mux.HandleFunc("POST /api/ndi/refresh", sameOrigin(func(w http.ResponseWriter, r *http.Request) { // NDI sources (0.2.7)
		e.refreshNDI()
		answer(w, nil)
	}))
	mux.HandleFunc("POST /api/omt/refresh", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		e.refreshOMT()
		answer(w, nil)
	}))
	// One waiting request serves all pictures (a browser only opens a few connections per host): it answers as soon
	// as one tile has a newer picture than "have" says, at the latest after half a second.
	mux.HandleFunc("GET /api/previews", func(w http.ResponseWriter, r *http.Request) {
		var have [5]uint64
		for i, v := range strings.SplitN(r.URL.Query().Get("have"), ",", 5) {
			have[i], _ = strconv.ParseUint(v, 10, 64)
		}
		limit := time.After(500 * time.Millisecond)
		for {
			wait := nextPreview() // taken before looking, so no picture slips through
			if list := e.newPreviews(have); len(list) > 0 {
				writeJSON(w, list)
				return
			}
			select {
			case <-wait:
			case <-limit:
				writeJSON(w, []Preview{})
				return
			case <-r.Context().Done():
				return
			}
		}
	})
	return mux
}

// listenWeb opens the interface port, loopback only.
func listenWeb(addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("the interface only listens on a loopback address")
	}
	return net.Listen("tcp", net.JoinHostPort(host, port))
}
