// FastVideo Sender: sends up to four SDI tiles as SRT callers (one input in several qualities, several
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
	"time"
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
		// size, repeats and age of the log stay within limits (logfile.go)
		if lf, err := openLogFile(*logPath); err == nil {
			log.SetOutput(lf)
			defer lf.Close()
		}
	}
	log.Printf("FastVideo Sender %s starting", version)
	initJob()
	noPowerThrottling()
	keepAwake()

	cfg, note, err := loadConfig(*cfgPath)
	if err != nil {
		fatal("The configuration could not be read:\n" + err.Error())
	}
	ln, err := listenWeb(cfg.WebAddr)
	if err != nil {
		fatal(fmt.Sprintf("The interface could not be opened on %s.\nIs FastVideo Sender running already?\n\n%v", cfg.WebAddr, err))
	}
	keepCrashReport(*logPath) // after the port is taken: a second start must not touch the file of the running one
	if note != "" && !*headless {
		go showError(note) // the program goes on meanwhile
	}
	initPreviewControl()
	setPreviewRate(cfg.PreviewFPS)
	engine := newEngine(cfg, *cfgPath)
	engine.start()
	tally := newStudioTally(filepath.Join(filepath.Dir(*cfgPath), "tally.json"))
	tally.onTally = engine.tallyChanged
	go engine.cameraLights(tally.present4)
	tally.start()
	talk := newTalkRoom(filepath.Join(filepath.Dir(*cfgPath), "talkback.json"), tally.config().Link, tally.events)
	cams := newStudioCameras(filepath.Join(filepath.Dir(*cfgPath), "cameras.json"), tally.config().Link, tally.events)
	tally.onLink = func(link string) { talk.setLink(link); cams.setLink(link) }
	talk.start()
	cams.start()
	go func() {
		if err := http.Serve(ln, newWebServer(engine, tally, talk, cams)); err != nil {
			log.Printf("web server stopped: %v", err)
		}
	}()
	url := "http://" + ln.Addr().String() + "/"
	log.Printf("interface on %s", url)
	reopen.start(filepath.Dir(*cfgPath))
	updates.start(filepath.Dir(*cfgPath), "sender", engine.activeCount)
	if *headless {
		select {}
	}
	runWindow(url, engine)
	cams.stop() // first: it stops driven cameras
	talk.stop()
	tally.stop()
	engine.stopAll()
	time.Sleep(200 * time.Millisecond) // let the goodbye packets leave
	srtCleanup()                       // libsrt's threads must not run into the process exit (exit code 127)
	log.Print("window closed, FastVideo Sender ends")
}

func fatal(msg string) {
	log.Print(msg)
	showError(msg)
	os.Exit(1)
}

// dataPaths: a config.json next to the program keeps everything there (development copy);
// otherwise %APPDATA%\FastVideoSender and %LOCALAPPDATA%\FastVideoSender.
func dataPaths() (cfg, logf string) {
	dir := exeDir()
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err == nil {
		return filepath.Join(dir, "config.json"), filepath.Join(dir, "fastvideo-sender.log")
	}
	roam, local := os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")
	if roam == "" || local == "" {
		return filepath.Join(dir, "config.json"), filepath.Join(dir, "fastvideo-sender.log")
	}
	cdir, ldir := filepath.Join(roam, "FastVideoSender"), filepath.Join(local, "FastVideoSender")
	os.MkdirAll(cdir, 0o700)
	os.MkdirAll(ldir, 0o700)
	return filepath.Join(cdir, "config.json"), filepath.Join(ldir, "fastvideo-sender.log")
}
