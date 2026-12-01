package main

// Announcement of the test chart: Piper (piper.exe with the English voice en_US-lessac-high, folder "piper" next to
// the program) turns the tile's text into a WAV file once; the file is kept in %LOCALAPPDATA%\FastVideoSender\speech,
// named after the voice and the text, so the same text is never rendered twice. The media process plays the file
// before the tone. Piper needs about 4 s (mostly loading the voice), so only one runs at a time.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const speechVoice = "en_US-lessac-high"

var (
	speechRender sync.Mutex // one piper.exe at a time
	speechMu     sync.Mutex // guards speechBusy
	speechBusy   = map[string]bool{}
)

// piperPaths finds piper.exe and the voice: next to the program (installed), or in third_party of the working copy.
func piperPaths() (exe, model string, err error) {
	dir := exeDir()
	for _, root := range []string{filepath.Join(dir, "piper"), filepath.Join(dir, "..", "third_party", "piper")} {
		exe, model = filepath.Join(root, "piper.exe"), filepath.Join(root, "voices", speechVoice+".onnx")
		if fileExists(exe) && fileExists(model) && fileExists(model+".json") {
			return exe, model, nil
		}
	}
	return "", "", errors.New("Piper (piper.exe and the voice " + speechVoice + ") not found next to the program")
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func speechDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "FastVideoSender", "speech")
}

func speechPath(text string) string {
	sum := sha256.Sum256([]byte(speechVoice + "\x00" + text))
	return filepath.Join(speechDir(), hex.EncodeToString(sum[:12])+".wav")
}

// cachedSpeech is the WAV file of this text, or "" if it was not rendered yet.
func cachedSpeech(text string) string {
	if p := speechPath(text); fileExists(p) {
		return p
	}
	return ""
}

// renderSpeech makes the WAV file of this text (if it is not there yet) and returns its path.
func renderSpeech(text string) (string, error) {
	speechRender.Lock()
	defer speechRender.Unlock()
	out := speechPath(text)
	if fileExists(out) {
		return out, nil
	}
	exe, model, err := piperPaths()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(speechDir(), 0o700); err != nil {
		return "", err
	}
	tmp := out + ".part"
	os.Remove(tmp)
	t0 := time.Now()
	cmd := exec.Command(exe, "--model", model, "--output_file", tmp)
	cmd.Dir = filepath.Dir(exe) // piper finds espeak-ng-data in its working directory
	cmd.Stdin = strings.NewReader(text + "\n")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	msg, err := cmd.CombinedOutput()
	if err != nil || !fileExists(tmp) {
		os.Remove(tmp)
		lines := strings.Split(strings.TrimSpace(string(msg)), "\n")
		return "", fmt.Errorf("Piper failed: %v %s", err, strings.TrimSpace(lines[len(lines)-1]))
	}
	if err := os.Rename(tmp, out); err != nil {
		return "", err
	}
	log.Printf("announcement rendered in %s: %q", time.Since(t0).Round(100*time.Millisecond), text)
	return out, nil
}

// speakLater renders the announcement in the background and then brings the tiles in line again (called with e.mu held).
func (e *Engine) speakLater(text string) {
	speechMu.Lock()
	if speechBusy[text] || e.speechErr != "" { // after a failure: again only when the text or the switch is changed

		speechMu.Unlock()
		return
	}
	speechBusy[text] = true
	speechMu.Unlock()
	go func() {
		_, err := renderSpeech(text)
		speechMu.Lock()
		delete(speechBusy, text)
		speechMu.Unlock()
		e.setSpeechErr(err)
		if err == nil {
			e.mu.Lock()
			e.applyLocked()
			e.mu.Unlock()
		}
	}()
}

func (e *Engine) setSpeechErr(err error) {
	speechMu.Lock()
	defer speechMu.Unlock()
	if err != nil {
		log.Printf("announcement: %v", err)
		e.speechErr = err.Error()
	} else {
		e.speechErr = ""
	}
}

func (e *Engine) speechError() string {
	speechMu.Lock()
	defer speechMu.Unlock()
	return e.speechErr
}

func (e *Engine) speechOff() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.ChartNoSpeech
}
