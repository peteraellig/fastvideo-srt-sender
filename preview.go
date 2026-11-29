package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The media processes read the time between two preview pictures from this shared block, so the rate can change
// while they run (a restart would interrupt the streams).
var (
	previewShared *int32
	previewMap    string
)

// previewGaps: pictures per second -> least time between two pictures in ms (a little under the exact value, so a
// picture that is due is not skipped because it came a millisecond early). 0 = no preview.
var previewGaps = map[float64]int32{0: 0, 1: 990, 5: 190, 12.5: 75, 25: 35}

func initPreviewControl() {
	previewMap = fmt.Sprintf("Local\\FastVideoStreamer-preview-%d", os.Getpid())
	name, _ := windows.UTF16PtrFromString(previewMap)
	h, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, 4, name)
	if err != nil {
		log.Printf("preview control: %v", err)
		previewMap = ""
		return
	}
	address, err := windows.MapViewOfFile(h, windows.FILE_MAP_WRITE, 0, 0, 4)
	if err != nil {
		log.Printf("preview control: %v", err)
		previewMap = ""
		return
	}
	previewShared = *(**int32)(unsafe.Pointer(&address))
}

func setPreviewRate(fps float64) {
	gap, ok := previewGaps[fps]
	if !ok {
		gap = previewGaps[12.5]
	}
	if previewShared != nil {
		atomic.StoreInt32(previewShared, gap)
	}
}

func (e *Engine) setPreviewFPS(fps float64) error {
	if _, ok := previewGaps[fps]; !ok {
		return errors.New("the preview rate must be 0, 1, 5, 12.5 or 25")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.PreviewFPS = fps
	setPreviewRate(fps)
	return saveConfig(e.cfgPath, e.cfg)
}
