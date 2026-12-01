package main

// Graphics cards of any maker: names from DXGI, load and memory from the Windows performance counters "GPU Engine"
// and "GPU Adapter Memory" (what the Task Manager shows). NVIDIA cards are read with nvidia-smi instead, which
// also knows temperature and power.

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	vendorNVIDIA = 0x10DE
	vendorIntel  = 0x8086
	vendorAMD    = 0x1002
)

type adapter struct {
	name      string
	vendor    uint32
	luid      string // as in the counter names: luid_0x00000000_0x0000fce7
	dedicated uint64 // bytes of own memory
}

var (
	dxgiDLL           = windows.NewLazySystemDLL("dxgi.dll")
	procCreateFactory = dxgiDLL.NewProc("CreateDXGIFactory1")
	iidDXGIFactory1   = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

// comCall calls method "index" of a COM object.
func comCall(object unsafe.Pointer, index int, args ...uintptr) uintptr {
	table := *(**[32]uintptr)(object)
	r, _, _ := syscall.SyscallN(table[index], append([]uintptr{uintptr(object)}, args...)...)
	return r
}

// adapters lists the graphics cards of this PC (software renderers left out).
func adapters() []adapter {
	var factory unsafe.Pointer
	if r, _, _ := procCreateFactory.Call(uintptr(unsafe.Pointer(&iidDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); int32(r) < 0 || factory == nil {
		return nil
	}
	defer comCall(factory, 2) // Release
	var list []adapter
	for i := 0; i < 16; i++ {
		var a unsafe.Pointer
		if int32(comCall(factory, 12, uintptr(i), uintptr(unsafe.Pointer(&a)))) < 0 || a == nil { // EnumAdapters1
			break
		}
		var d struct {
			Description                                   [128]uint16
			VendorID, DeviceID, SubSysID, Revision        uint32
			DedicatedVideo, DedicatedSystem, SharedMemory uintptr
			LuidLow                                       uint32
			LuidHigh                                      int32
			Flags                                         uint32
		}
		if int32(comCall(a, 10, uintptr(unsafe.Pointer(&d)))) >= 0 && d.Flags&2 == 0 && d.VendorID != 0x1414 { // GetDesc1
			list = append(list, adapter{name: windows.UTF16ToString(d.Description[:]), vendor: d.VendorID,
				luid: fmt.Sprintf("luid_0x%08x_0x%08x", uint32(d.LuidHigh), d.LuidLow), dedicated: uint64(d.DedicatedVideo)})
		}
		comCall(a, 2)
	}
	return list
}

func hasVendor(list []adapter, vendor uint32) bool {
	for _, a := range list {
		if a.vendor == vendor {
			return true
		}
	}
	return false
}

// explainProbe replaces the driver's "Unknown error occurred" with what is really the matter.
func explainProbe(p *Probe, list []adapter) {
	if len(list) == 0 {
		return // the cards could not be listed: leave the original text
	}
	for i := range p.Encoders {
		e := &p.Encoders[i]
		if e.Open {
			continue
		}
		switch e.Backend {
		case "nvidia":
			if !hasVendor(list, vendorNVIDIA) {
				e.Error = "no NVIDIA graphics card in this PC"
			} else {
				e.Error = "NVIDIA card found, but NVENC did not open: check the NVIDIA driver (" + e.Error + ")"
			}
		case "intel":
			if !hasVendor(list, vendorIntel) {
				e.Error = "no Intel graphics in this PC (Quick Sync needs it)"
			} else {
				e.Error = "Intel graphics found, but Quick Sync did not open: check the Intel driver (" + e.Error + ")"
			}
		}
	}
}

// ---- performance counters ----

var (
	pdhDLL            = windows.NewLazySystemDLL("pdh.dll")
	procPdhOpen       = pdhDLL.NewProc("PdhOpenQueryW")
	procPdhAddEnglish = pdhDLL.NewProc("PdhAddEnglishCounterW") // English names also on a German Windows
	procPdhCollect    = pdhDLL.NewProc("PdhCollectQueryData")
	procPdhArray      = pdhDLL.NewProc("PdhGetFormattedCounterArrayW")
)

type gpuCounters struct{ query, engines, memory uintptr }

func openGPUCounters() (*gpuCounters, error) {
	c := &gpuCounters{}
	if r, _, _ := procPdhOpen.Call(0, 0, uintptr(unsafe.Pointer(&c.query))); r != 0 {
		return nil, fmt.Errorf("PdhOpenQuery 0x%x", r)
	}
	add := func(path string, handle *uintptr) error {
		p, _ := windows.UTF16PtrFromString(path)
		if r, _, _ := procPdhAddEnglish.Call(c.query, uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(handle))); r != 0 {
			return fmt.Errorf("counter %s: 0x%x", path, r)
		}
		return nil
	}
	if err := errors.Join(add(`\GPU Engine(*)\Utilization Percentage`, &c.engines), add(`\GPU Adapter Memory(*)\Dedicated Usage`, &c.memory)); err != nil {
		return nil, err
	}
	procPdhCollect.Call(c.query) // a load value needs two samples
	return c, nil
}

// values returns instance name (lower case) -> value of a wildcard counter.
func counterValues(counter uintptr, each func(name string, value float64)) {
	const formatDouble, moreData = 0x200, 0x800007D2
	type item struct {
		name   *uint16
		status uint32
		_      uint32
		value  float64
	}
	var size, count uint32
	r, _, _ := procPdhArray.Call(counter, formatDouble, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if uint32(r) != moreData || size == 0 {
		return
	}
	buffer := make([]uint64, size/8+64) // aligned; some room for instances that appear in between
	size = uint32(len(buffer) * 8)
	if r, _, _ = procPdhArray.Call(counter, formatDouble, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buffer[0]))); r != 0 {
		return
	}
	for _, it := range unsafe.Slice((*item)(unsafe.Pointer(&buffer[0])), count) {
		if it.status <= 1 && it.name != nil { // valid data, new data
			each(strings.ToLower(windows.UTF16PtrToString(it.name)), it.value)
		}
	}
}

// sample returns one entry per adapter. As in the Task Manager: the processes using an engine are added up, and of
// several engines of one kind the busiest counts.
func (c *gpuCounters) sample(list []adapter) []GPUStats {
	if r, _, _ := procPdhCollect.Call(c.query); r != 0 {
		return nil
	}
	engines := map[string]map[string]float64{} // luid -> "eng_3|videodecode" -> percent
	counterValues(c.engines, func(name string, v float64) {
		// pid_1234_luid_0x00000000_0x0000fce7_phys_0_eng_1_engtype_videodecode
		at, eng, kind := strings.Index(name, "luid_"), strings.Index(name, "_eng_"), strings.Index(name, "_engtype_")
		if at < 0 || eng < 0 || kind < 0 || at+len("luid_0x00000000_0x00000000") > len(name) {
			return
		}
		luid := name[at : at+len("luid_0x00000000_0x00000000")]
		if engines[luid] == nil {
			engines[luid] = map[string]float64{}
		}
		engines[luid][name[eng+1:kind]+"|"+name[kind+len("_engtype_"):]] += v
	})
	used := map[string]float64{}
	counterValues(c.memory, func(name string, v float64) {
		if len(name) >= len("luid_0x00000000_0x00000000") {
			used[name[:len("luid_0x00000000_0x00000000")]] += v
		}
	})
	var out []GPUStats
	for _, a := range list {
		g := GPUStats{Name: a.name, Source: "windows", Vendor: a.vendor, Util: 0, Enc: -1, Dec: -1, Copy: -1, MemUsed: -1, MemAll: -1, Temp: -1, Power: -1}
		for key, v := range engines[a.luid] {
			v = min(100, v)
			kind := key[strings.Index(key, "|")+1:]
			switch {
			case kind == "3d":
				g.Util = max(g.Util, v)
			case strings.HasPrefix(kind, "videoencode"):
				g.Enc = max(g.Enc, v)
			case strings.HasPrefix(kind, "videodecode"):
				g.Dec = max(g.Dec, v)
			case strings.HasPrefix(kind, "copy"):
				g.Copy = max(g.Copy, v)
			}
		}
		if a.dedicated >= 1<<30 { // integrated graphics have next to no memory of their own: no bar for it
			g.MemAll = float64(a.dedicated) / (1 << 20)
			g.MemUsed = used[a.luid] / (1 << 20)
		}
		out = append(out, g)
	}
	// the card with the most memory of its own first
	sort.SliceStable(out, func(i, j int) bool { return out[i].MemAll > out[j].MemAll })
	return out
}
