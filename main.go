// FastVideo Streamer: sends up to four SDI tiles as SRT callers (one input in several qualities, several
// inputs, or a mix) and receives one SRT stream as a caller. Go controls; a C++ media process per input
// captures (DeckLink code from FastVideo Native), encodes with CBR and muxes MPEG-TS.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

var version = "dev"

func main() {
	headless := flag.Bool("headless", false, "run without the window (interface in a browser)")
	defCfg, defLog := dataPaths()
	cfgPath := flag.String("config", defCfg, "configuration file")
	logPath := flag.String("log", defLog, "log file; \"-\" writes to the console")
	flag.Parse()
	if b, err := os.ReadFile(filepath.Join(exeDir(), "VERSION")); err == nil && version == "dev" {
		version = strings.TrimSpace(string(b))
	}

	if *logPath != "-" {
		if st, err := os.Stat(*logPath); err == nil && st.Size() > 5<<20 {
			os.Remove(*logPath + ".old")
			os.Rename(*logPath, *logPath+".old")
		}
		if f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			log.SetOutput(f)
		}
	}
	log.Printf("FastVideo Streamer %s starting", version)
	initJob()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fatal("The configuration could not be read:\n" + err.Error())
	}
	ln, err := listenWeb(cfg.WebAddr)
	if err != nil {
		fatal(fmt.Sprintf("The interface could not be opened on %s.\nIs FastVideo Streamer running already?\n\n%v", cfg.WebAddr, err))
	}
	initPreviewControl()
	setPreviewRate(cfg.PreviewFPS)
	engine := newEngine(cfg, *cfgPath)
	engine.start()
	go func() {
		if err := http.Serve(ln, newWebServer(engine)); err != nil {
			log.Printf("web server stopped: %v", err)
		}
	}()
	url := "http://" + ln.Addr().String() + "/"
	log.Printf("interface on %s", url)
	if *headless {
		select {}
	}
	runWindow(url, engine)
	engine.stopAll()
	log.Print("window closed, FastVideo Streamer ends")
}

func fatal(msg string) {
	log.Print(msg)
	showError(msg)
	os.Exit(1)
}

// dataPaths: a config.json next to the program keeps everything there (development copy);
// otherwise %APPDATA%\FastVideoStreamer and %LOCALAPPDATA%\FastVideoStreamer.
func dataPaths() (cfg, logf string) {
	dir := exeDir()
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err == nil {
		return filepath.Join(dir, "config.json"), filepath.Join(dir, "fastvideo-streamer.log")
	}
	roam, local := os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")
	if roam == "" || local == "" {
		return filepath.Join(dir, "config.json"), filepath.Join(dir, "fastvideo-streamer.log")
	}
	cdir, ldir := filepath.Join(roam, "FastVideoStreamer"), filepath.Join(local, "FastVideoStreamer")
	os.MkdirAll(cdir, 0o700)
	os.MkdirAll(ldir, 0o700)
	return filepath.Join(cdir, "config.json"), filepath.Join(ldir, "fastvideo-streamer.log")
}
