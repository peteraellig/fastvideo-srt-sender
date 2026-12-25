package talkback

// Sound devices through WASAPI, called directly (no cgo, no extra DLL). Shared mode: other programs can use the same
// device, and Windows converts to 48 kHz. Every open device has its own locked thread. A stream that ends, because the
// device was unplugged for example, returns an error; the caller opens it anew (keepOpen in engine.go).

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Device is one sound device. The ID is that of Windows; it changes with the USB port, the name then still fits.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var (
	ole32            = windows.NewLazySystemDLL("ole32.dll")
	coCreateInstance = ole32.NewProc("CoCreateInstance")
	propVariantClear = ole32.NewProc("PropVariantClear")
	avrt             = windows.NewLazySystemDLL("avrt.dll")
	avSetThread      = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	avRevertThread   = avrt.NewProc("AvRevertMmThreadCharacteristics")

	clsidEnumerator   = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidEnumerator     = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidAudioClient    = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidRenderClient   = windows.GUID{Data1: 0xF294ACFC, Data2: 0x3146, Data3: 0x4483, Data4: [8]byte{0xA7, 0xBF, 0xAD, 0xDC, 0xA7, 0xC2, 0x60, 0xE2}}
	iidCaptureClient  = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	subtypeFloat      = windows.GUID{Data1: 3, Data2: 0, Data3: 0x10, Data4: [8]byte{0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71}}
	friendlyNameGUID  = windows.GUID{Data1: 0xA45C254E, Data2: 0xDF1C, Data3: 0x4EFD, Data4: [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}}
	errNoDevice       = errors.New("not plugged in")
	usbPortNumber     = regexp.MustCompile(`\(\d+- `) // "Headset (2- Logitech ...)": the same device on another USB port
	deviceStallMillis = uint32(2000)
)

const (
	flowRender  = 0
	flowCapture = 1

	shareModeShared    = 0
	flagEventCallback  = 0x00040000
	flagDefaultQuality = 0x08000000
	flagAutoConvert    = 0x80000000
	bufferSilent       = 2
	bufferDuration     = 200000 // 20 ms in units of 100 ns
	formatExtensible   = 0xFFFE
)

// waveFormat is WAVEFORMATEXTENSIBLE; the first fields are WAVEFORMATEX.
type waveFormat struct {
	Tag        uint16
	Channels   uint16
	Rate       uint32
	BytesSec   uint32
	Align      uint16
	Bits       uint16
	Extra      uint16
	ValidBits  uint16
	Mask       uint32
	SubFormat  windows.GUID
	mustBe40In [0]byte
}

func ptrAt(p uintptr) unsafe.Pointer { return unsafe.Add(unsafe.Pointer(nil), p) }

// com calls method number index of a COM object.
//
//go:uintptrescapes
func com(obj uintptr, index int, args ...uintptr) error {
	vtable := *(*uintptr)(ptrAt(obj))
	method := *(*uintptr)(ptrAt(vtable + uintptr(index)*8))
	r, _, _ := syscall.SyscallN(method, append([]uintptr{obj}, args...)...)
	return hresult(r)
}

func hresult(r uintptr) error {
	h := uint32(r)
	if h&0x80000000 == 0 {
		return nil
	}
	switch h {
	case 0x88890004, 0x80070490: // device invalidated, not found
		return errNoDevice
	case 0x8889000A:
		return errors.New("another program uses this device alone")
	case 0x88890010:
		return errors.New("the Windows audio service is not running")
	case 0x80070005:
		return errors.New("Windows does not allow microphones for this program (Settings, Privacy, Microphone, desktop apps)")
	}
	return fmt.Errorf("Windows sound error 0x%08X", h)
}

func release(obj uintptr) {
	if obj != 0 {
		com(obj, 2)
	}
}

func comInit() func() {
	runtime.LockOSThread()
	err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	return func() {
		if err == nil || errors.Is(err, syscall.Errno(1)) { // S_FALSE: was initialised already, counts as well
			windows.CoUninitialize()
		}
		runtime.UnlockOSThread()
	}
}

func enumerator() (uintptr, error) {
	var e uintptr
	r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, 23, /* CLSCTX_ALL */
		uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&e)))
	return e, hresult(r)
}

func takeString(p uintptr) string {
	if p == 0 {
		return ""
	}
	s := windows.UTF16PtrToString((*uint16)(ptrAt(p)))
	windows.CoTaskMemFree(ptrAt(p))
	return s
}

func describe(dev uintptr) (d Device) {
	var id uintptr
	if com(dev, 5, uintptr(unsafe.Pointer(&id))) == nil {
		d.ID = takeString(id)
	}
	var store uintptr
	if com(dev, 4, 0, uintptr(unsafe.Pointer(&store))) != nil {
		return d
	}
	defer release(store)
	key := struct {
		guid windows.GUID
		pid  uint32
	}{friendlyNameGUID, 14}
	var v struct { // PROPVARIANT
		kind uint16
		_    [6]byte
		val  uintptr
		_    uintptr
	}
	if com(store, 5, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&v))) == nil && v.kind == 31 && v.val != 0 {
		d.Name = windows.UTF16PtrToString((*uint16)(ptrAt(v.val)))
	}
	propVariantClear.Call(uintptr(unsafe.Pointer(&v)))
	return d
}

// each calls f with every active device of one direction until f returns false. COM must be initialised.
func each(flow uintptr, f func(dev uintptr, d Device) bool) error {
	e, err := enumerator()
	if err != nil {
		return err
	}
	defer release(e)
	var list uintptr
	if err := com(e, 3, flow, 1 /* active */, uintptr(unsafe.Pointer(&list))); err != nil {
		return err
	}
	defer release(list)
	var n uint32
	if err := com(list, 3, uintptr(unsafe.Pointer(&n))); err != nil {
		return err
	}
	for i := uint32(0); i < n; i++ {
		var dev uintptr
		if com(list, 4, uintptr(i), uintptr(unsafe.Pointer(&dev))) != nil {
			continue
		}
		more := f(dev, describe(dev))
		release(dev)
		if !more {
			break
		}
	}
	return nil
}

// Devices lists the inputs and outputs that are plugged in.
func Devices() (in, out []Device, err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer comInit()()
		in, out = []Device{}, []Device{}
		err = each(flowCapture, func(_ uintptr, d Device) bool { in = append(in, d); return true })
		if err == nil {
			err = each(flowRender, func(_ uintptr, d Device) bool { out = append(out, d); return true })
		}
	}()
	<-done
	return
}

func sameName(a, b string) bool {
	return strings.EqualFold(usbPortNumber.ReplaceAllString(a, "("), usbPortNumber.ReplaceAllString(b, "("))
}

// choose finds the wanted device: by ID, else by exact name, else by the name without the number Windows puts in
// front when the device is on another USB port. -1 = not there.
func choose(list []Device, want Device) int {
	for _, fits := range []func(Device) bool{
		func(d Device) bool { return want.ID != "" && d.ID == want.ID },
		func(d Device) bool { return want.Name != "" && d.Name == want.Name },
		func(d Device) bool { return want.Name != "" && sameName(d.Name, want.Name) },
	} {
		for i, d := range list {
			if fits(d) {
				return i
			}
		}
	}
	return -1
}

// openClient opens the device in shared mode with float samples at 48 kHz and its own number of channels.
func openClient(flow uintptr, want Device) (client uintptr, channels int, err error) {
	var list []Device
	if err := each(flow, func(_ uintptr, d Device) bool { list = append(list, d); return true }); err != nil {
		return 0, 0, err
	}
	i := choose(list, want)
	if i < 0 {
		return 0, 0, errNoDevice
	}
	err = errNoDevice
	if e := each(flow, func(dev uintptr, d Device) bool {
		if d.ID != list[i].ID {
			return true
		}
		err = com(dev, 3, uintptr(unsafe.Pointer(&iidAudioClient)), 23, 0, uintptr(unsafe.Pointer(&client)))
		return false
	}); e != nil {
		err = e
	}
	if err != nil {
		return 0, 0, err
	}
	fail := func(err error) (uintptr, int, error) { release(client); return 0, 0, err }
	var mix uintptr
	if err := com(client, 8, uintptr(unsafe.Pointer(&mix))); err != nil {
		return fail(err)
	}
	own := (*waveFormat)(ptrAt(mix)) // only the fields the size says are there may be read
	f := waveFormat{Tag: formatExtensible, Channels: own.Channels, Rate: rate, Bits: 32, Extra: 22, ValidBits: 32, SubFormat: subtypeFloat}
	if own.Tag == formatExtensible && own.Extra >= 22 {
		f.Mask = own.Mask
	}
	windows.CoTaskMemFree(ptrAt(mix))
	if f.Channels == 0 || f.Channels > 64 {
		return fail(errors.New("this device has no usable sound format"))
	}
	f.Align = f.Channels * 4
	f.BytesSec = rate * uint32(f.Align)
	if err := com(client, 3, shareModeShared, flagEventCallback|flagAutoConvert|flagDefaultQuality, bufferDuration, 0,
		uintptr(unsafe.Pointer(&f)), 0); err != nil {
		return fail(err)
	}
	return client, int(f.Channels), nil
}

func proAudio() func() {
	name, _ := windows.UTF16PtrFromString("Pro Audio")
	var index uint32
	h, _, _ := avSetThread.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&index)))
	return func() {
		if h != 0 {
			avRevertThread.Call(h)
		}
	}
}

// stream is the common part of capture and playback: it opens the device, says so, and calls step at every event of
// the device until quit closes or something fails.
func stream(flow uintptr, want Device, service *windows.GUID, quit <-chan struct{}, opened func(),
	prepare func(client, svc uintptr, channels int) (step func() error, err error)) error {
	defer comInit()()
	defer proAudio()()
	client, channels, err := openClient(flow, want)
	if err != nil {
		return err
	}
	defer release(client)
	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	if err := com(client, 13, uintptr(event)); err != nil {
		return err
	}
	var svc uintptr
	if err := com(client, 14, uintptr(unsafe.Pointer(service)), uintptr(unsafe.Pointer(&svc))); err != nil {
		return err
	}
	defer release(svc)
	step, err := prepare(client, svc, channels)
	if err != nil {
		return err
	}
	if err := com(client, 10); err != nil {
		return err
	}
	defer com(client, 11)
	opened()
	for {
		select {
		case <-quit:
			return nil
		default:
		}
		switch r, err := windows.WaitForSingleObject(event, deviceStallMillis); r {
		case windows.WAIT_OBJECT_0:
		case uint32(windows.WAIT_TIMEOUT):
			return errors.New("the device has stopped working")
		default:
			return err
		}
		if err := step(); err != nil {
			return err
		}
	}
}

// capture hands on what the device records, as pairs left/right. A device with one channel gives it on both sides,
// of a device with more than two the first two are taken.
func capture(want Device, quit <-chan struct{}, opened func(), take func(pcm []float32)) error {
	return stream(flowCapture, want, &iidCaptureClient, quit, opened, func(_, svc uintptr, ch int) (func() error, error) {
		var pcm []float32
		return func() error {
			for {
				var next uint32
				if err := com(svc, 5, uintptr(unsafe.Pointer(&next))); err != nil {
					return err
				}
				if next == 0 {
					return nil
				}
				var data uintptr
				var frames, flags uint32
				if err := com(svc, 3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0); err != nil {
					return err
				}
				if cap(pcm) < int(frames)*2 {
					pcm = make([]float32, frames*2)
				}
				pcm = pcm[:frames*2]
				if flags&bufferSilent != 0 || data == 0 {
					clear(pcm)
				} else {
					fromDevice(pcm, unsafe.Slice((*float32)(ptrAt(data)), int(frames)*ch), ch)
				}
				if err := com(svc, 4, uintptr(frames)); err != nil {
					return err
				}
				if frames > 0 {
					take(pcm)
				}
			}
		}, nil
	})
}

// playback fetches pairs left/right whenever the device has room.
func playback(want Device, quit <-chan struct{}, opened func(), give func(pcm []float32)) error {
	return stream(flowRender, want, &iidRenderClient, quit, opened, func(client, svc uintptr, ch int) (func() error, error) {
		var size uint32
		if err := com(client, 4, uintptr(unsafe.Pointer(&size))); err != nil {
			return nil, err
		}
		pcm := make([]float32, size*2)
		return func() error {
			var waiting uint32
			if err := com(client, 6, uintptr(unsafe.Pointer(&waiting))); err != nil {
				return err
			}
			free := size - min(waiting, size)
			if free == 0 {
				return nil
			}
			var data uintptr
			if err := com(svc, 3, uintptr(free), uintptr(unsafe.Pointer(&data))); err != nil {
				return err
			}
			give(pcm[:free*2])
			toDevice(unsafe.Slice((*float32)(ptrAt(data)), int(free)*ch), pcm[:free*2], ch)
			return com(svc, 4, uintptr(free), 0)
		}, nil
	})
}

func fromDevice(pcm, dev []float32, ch int) {
	for i := range len(pcm) / 2 {
		l := dev[i*ch]
		r := l
		if ch > 1 {
			r = dev[i*ch+1]
		}
		if l != l || math.IsInf(float64(l), 0) { // a broken driver must not poison the filters
			l = 0
		}
		if r != r || math.IsInf(float64(r), 0) {
			r = 0
		}
		pcm[2*i], pcm[2*i+1] = l, r
	}
}

func toDevice(dev, pcm []float32, ch int) {
	clear(dev)
	for i := range len(pcm) / 2 {
		if ch == 1 {
			dev[i] = (pcm[2*i] + pcm[2*i+1]) / 2
		} else {
			dev[i*ch], dev[i*ch+1] = pcm[2*i], pcm[2*i+1]
		}
	}
}
