package main

import (
	"log"
	"syscall"
	"unsafe"
)

// keepAwake keeps Windows from going to standby by itself while this program runs, also without its window: standby
// would end every stream (1.0.15, from the macOS version). The screen may still switch off. The request ends with the
// process. The operator can still send the PC to standby. The same file in SRT Bridge, receiver and sender.
func keepAwake() {
	type reason struct {
		version, flags uint32
		text           *uint16
		_              [2]uintptr // the union in REASON_CONTEXT is larger than the plain text
	}
	const simpleString, systemRequired = 1, 1
	text, _ := syscall.UTF16PtrFromString("live video streams")
	k := syscall.NewLazyDLL("kernel32.dll")
	h, _, err := k.NewProc("PowerCreateRequest").Call(uintptr(unsafe.Pointer(&reason{flags: simpleString, text: text})))
	if h == 0 || h == ^uintptr(0) {
		log.Printf("standby could not be blocked: %v", err)
		return
	}
	if ok, _, err := k.NewProc("PowerSetRequest").Call(h, systemRequired); ok == 0 {
		log.Printf("standby could not be blocked: %v", err)
		return
	}
	log.Printf("no standby while the program runs")
}
