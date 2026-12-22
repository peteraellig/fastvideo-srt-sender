package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// Settings that survive a power failure, and a trace of a crash of this program (0.2.13).
// This file is the same in fastvideo SRT sender and receiver.

// writeSynced writes b to a file next to path and puts it in place of path only when it is really on the disk.
// Without the Sync a power failure could leave a file of the right length full of zeros.
func writeSynced(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeConfigFile keeps the settings before this change as <path>.bak. A damaged file never becomes the copy.
func writeConfigFile(path string, b []byte) error {
	if old, err := os.ReadFile(path); err == nil && json.Valid(old) && string(old) != string(b) {
		if err := writeSynced(path+".bak", old); err != nil {
			log.Printf("the copy of the settings could not be written: %v", err)
		}
	}
	return writeSynced(path, b)
}

// loadConfig reads the settings. A damaged file does not keep the program from starting: the copy of the settings
// before the last change takes its place, without one the standard settings; the damaged file stays as <path>.damaged.
// note tells the operator about it.
func loadConfig(path string) (c Config, note string, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c = firstConfig()
		return c, "", saveConfig(path, c)
	}
	if err == nil {
		if c, err = parseConfig(path, b); err == nil {
			return c, "", nil
		}
	}
	reason := err
	if rerr := os.Rename(path, path+".damaged"); rerr != nil {
		log.Printf("the damaged settings could not be put aside: %v", rerr)
	}
	b, err = os.ReadFile(path + ".bak")
	if err == nil {
		c, err = parseConfig(path, b)
	}
	if err == nil {
		note = "The settings file was damaged. The program uses the copy from before the last change; please check the settings."
	} else {
		c = firstConfig()
		note = "The settings file was damaged and there is no usable copy. The program starts with the standard settings; stored productions can be loaded as usual."
	}
	log.Printf("%s (%v)", note, reason)
	if err := saveConfig(path, c); err != nil {
		log.Printf("the settings could not be saved: %v", err)
	}
	return c, fmt.Sprintf("%s\n\nThe damaged file is kept as:\n%s", note, path+".damaged"), nil
}

// keepCrashReport: this program has no console, so what Go writes when it crashes went nowhere. It now goes to
// <log>-crash.txt; the next start puts it into the log and keeps the file as <log>-crash.old.txt.
func keepCrashReport(logPath string) {
	if logPath == "-" {
		return // a console is there
	}
	base := strings.TrimSuffix(logPath, filepath.Ext(logPath)) + "-crash"
	if b, err := os.ReadFile(base + ".txt"); err == nil && len(b) > 0 {
		at := ""
		if st, err := os.Stat(base + ".txt"); err == nil {
			at = st.ModTime().Format(" on 2006-01-02 15:04:05")
		}
		log.Printf("ERROR the program crashed%s, all of it in %s.old.txt:\n%s", at, base, strings.TrimSpace(string(b[:min(len(b), 3000)])))
		os.Rename(base+".txt", base+".old.txt")
	}
	f, err := os.OpenFile(base+".txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err == nil {
		err = debug.SetCrashOutput(f, debug.CrashOptions{}) // keeps its own handle
		f.Close()
	}
	if err != nil {
		log.Printf("crash report: %v", err)
	}
	// Test switch FVS_TEST_PANIC=<seconds>: a deliberate crash after that time.
	if n, err := strconv.Atoi(os.Getenv("FVS_TEST_PANIC")); err == nil {
		time.AfterFunc(time.Duration(n)*time.Second, func() { panic("FVS_TEST_PANIC") })
	}
}
