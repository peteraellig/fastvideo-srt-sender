package main

import (
	"log"
	"syscall"
	"unsafe"
)

// noPowerThrottling takes this process out of Windows power throttling (EcoQoS). Without it Windows moves a
// program whose window is in the background (the operator works in vMix) to the efficiency cores. 2026-12-03, 4K50
// test: the hidden media process then needed 3.8 instead of 1.5 ms per picture conversion, fell behind the
// stream, and data was lost before the decoder (picture and sound errors with SRT reporting no loss). Same
// protection as in FastVideo, FastIntercom and FastAudio. The media process does the same for itself (media.cpp).
func noPowerThrottling() {
	type state struct{ version, controlMask, stateMask uint32 }
	const processPowerThrottling = 4
	s := state{version: 1, controlMask: 1 | 4} // EXECUTION_SPEED | IGNORE_TIMER_RESOLUTION, state 0 = off
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("SetProcessInformation")
	h, _ := syscall.GetCurrentProcess()
	r, _, err := proc.Call(uintptr(h), processPowerThrottling, uintptr(unsafe.Pointer(&s)), unsafe.Sizeof(s))
	if r == 0 {
		log.Printf("power throttling could not be switched off: %v", err)
		return
	}
	log.Printf("power throttling off")
}
