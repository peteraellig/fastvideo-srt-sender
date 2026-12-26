package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	user32            = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW   = user32.NewProc("MessageBoxW")
	procSetWindowLong = user32.NewProc("SetWindowLongPtrW")
	procCallWndProc   = user32.NewProc("CallWindowProcW")
	procSysParamInfo  = user32.NewProc("SystemParametersInfoW")
	procSetWindowPos  = user32.NewProc("SetWindowPos")
)

// The window opens at this size, smaller if the screen (without the taskbar)
// is smaller, and in the middle of it.
const (
	windowWidth  = 1900
	windowHeight = 1060
)

// workArea is the part of the main screen the taskbar leaves free, in the
// same (scaled) pixels the window is made with.
func workArea() (x, y, w, h int) {
	var r struct{ Left, Top, Right, Bottom int32 }
	const spiGetWorkArea = 0x0030
	if ok, _, _ := procSysParamInfo.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&r)), 0); ok == 0 {
		return 0, 0, windowWidth, windowHeight
	}
	return int(r.Left), int(r.Top), int(r.Right - r.Left), int(r.Bottom - r.Top)
}

const (
	wmClose        = 0x0010
	gwlpWndProc    = ^uintptr(3) // -4
	mbYesNo        = 0x00000004
	mbIconQuestion = 0x00000020
	mbIconError    = 0x00000010
	mbDefButton2   = 0x00000100
	idYes          = 6
)

func messageBox(hwnd uintptr, text, title string, flags uintptr) uintptr {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(title)
	r, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags)
	return r
}

func showError(msg string) {
	messageBox(0, msg, "fastvideo SRT sender", mbIconError)
}

// runWindow shows the interface in its own window and returns when the
// window is closed. Closing the window ends the sender, so it asks first
// while tiles are sending. It can also close and open again by itself, see reopen_windows.go.
func runWindow(url string, e *Engine) {
	runProgramWindow(url, windowSpec{
		title:  "fastvideo SRT sender",
		folder: "FastVideoSender",
		width:  windowWidth,
		height: windowHeight,
		hwnd:   &mainWindow,
		mayClose: func(h uintptr) bool {
			n := e.activeCount()
			if n == 0 {
				return true
			}
			text := fmt.Sprintf("%d connection(s) are active.\n\nClosing this window ends FastVideo Sender and stops all streams.\n\nEnd FastVideo Sender?", n)
			return messageBox(h, text, "fastvideo SRT sender", mbYesNo|mbIconQuestion|mbDefButton2) == idYes
		},
		noWindow: "The window could not be opened. Is the Microsoft Edge WebView2 runtime installed?\n\nThe sender keeps running; open " + url + " in a browser, or end it in the Task Manager.",
	})
}
