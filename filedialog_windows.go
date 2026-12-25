package main

// The Windows windows «Open» and «Save as» for productions. The interface is a web page and cannot give the program a
// path, so the program opens them itself, in front of its own window.

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var (
	mainWindow atomic.Uintptr // set by runWindow; 0 without a window

	comdlg32            = syscall.NewLazyDLL("comdlg32.dll")
	procGetOpenFileName = comdlg32.NewProc("GetOpenFileNameW")
	procGetSaveFileName = comdlg32.NewProc("GetSaveFileNameW")
	procDlgError        = comdlg32.NewProc("CommDlgExtendedError")
	ole32               = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx  = ole32.NewProc("CoInitializeEx")
	procCoUninitialize  = ole32.NewProc("CoUninitialize")
)

// openFileName is OPENFILENAMEW.
type openFileName struct {
	structSize    uint32
	owner         uintptr
	instance      uintptr
	filter        *uint16
	customFilter  *uint16
	maxCustFilter uint32
	filterIndex   uint32
	file          *uint16
	maxFile       uint32
	fileTitle     *uint16
	maxFileTitle  uint32
	initialDir    *uint16
	title         *uint16
	flags         uint32
	fileOffset    uint16
	fileExtension uint16
	defExt        *uint16
	custData      uintptr
	hook          uintptr
	templateName  *uint16
	reserved1     uintptr
	reserved2     uint32
	flagsEx       uint32
}

var dialogOpen sync.Mutex

// askPath opens the window and returns the chosen path, "" when it was cancelled. start is offered at first: a whole
// path, so that Windows does not begin in the folder used last.
func askPath(save bool, title, start string) (string, error) {
	if !dialogOpen.TryLock() {
		return "", errors.New("a file window is open already")
	}
	defer dialogOpen.Unlock()
	runtime.LockOSThread() // the window and its COM objects belong to this thread
	defer runtime.UnlockOSThread()
	const apartmentThreaded = 2
	if r, _, _ := procCoInitializeEx.Call(0, apartmentThreaded); int32(r) >= 0 {
		defer procCoUninitialize.Call()
	}
	const (
		overwritePrompt = 0x2
		hideReadOnly    = 0x4
		noChangeDir     = 0x8
		pathMustExist   = 0x800
		fileMustExist   = 0x1000
		explorer        = 0x80000
		dontAddRecent   = 0x2000000
	)
	buf := make([]uint16, 4096)
	copy(buf[:len(buf)-1], utf16.Encode([]rune(start)))
	filter := utf16.Encode([]rune("Production (*.json)\x00*.json\x00\x00"))
	caption, _ := syscall.UTF16PtrFromString(title)
	ext, _ := syscall.UTF16PtrFromString("json")
	o := openFileName{owner: mainWindow.Load(), filter: &filter[0], filterIndex: 1, file: &buf[0], maxFile: uint32(len(buf)),
		title: caption, defExt: ext, flags: explorer | pathMustExist | hideReadOnly | noChangeDir | dontAddRecent}
	o.structSize = uint32(unsafe.Sizeof(o))
	proc := procGetOpenFileName
	if save {
		proc = procGetSaveFileName
		o.flags |= overwritePrompt
	} else {
		o.flags |= fileMustExist
	}
	if ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&o))); ok == 0 {
		if code, _, _ := procDlgError.Call(); code != 0 {
			return "", fmt.Errorf("the file window could not be opened (error %#x)", code)
		}
		return "", nil
	}
	return syscall.UTF16ToString(buf), nil
}

// productionDialogs: name "" in the answer = cancelled. In the tests other functions take the place of the windows.
func productionDialogs(mux *http.ServeMux, e *Engine, ask func(save bool, title, start string) (string, error), replace func(name string) bool) {
	type result struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Listed bool   `json:"listed"` // it is in the list of this program
	}
	mux.HandleFunc("POST /api/import-production", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		path, err := ask(false, "Import a production", "")
		var name string
		if err == nil && path != "" {
			name, err = e.importProduction(path, replace)
		}
		if err != nil {
			answer(w, err)
			return
		}
		writeJSON(w, result{name, path, name != ""})
	}))
	mux.HandleFunc("POST /api/save-production-as", sameOrigin(func(w http.ResponseWriter, r *http.Request) {
		var name string
		var listed bool
		path, err := ask(true, "Save the production as", e.saveAsStart())
		if err == nil && path != "" {
			name, listed, err = e.saveProductionAs(path)
		}
		if err != nil {
			answer(w, err)
			return
		}
		writeJSON(w, result{name, path, listed})
	}))
}

func askReplace(name string) bool {
	return messageBox(mainWindow.Load(), fmt.Sprintf("There is a production %q in the list already.\n\nReplace it?", name),
		"fastvideo SRT sender", mbYesNo|mbIconQuestion|mbDefButton2) == idYes
}

// sameFolder: Windows does not tell capital letters apart.
func sameFolder(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }
