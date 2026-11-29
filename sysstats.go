package main

import (
	"bufio"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// SysStats is the system tile: sampled once a second.
type SysStats struct {
	CPUName string     `json:"cpu_name"`
	Threads int        `json:"threads"`
	CPU     float64    `json:"cpu"`     // whole PC, percent
	AppCPU  float64    `json:"app_cpu"` // this program with its child processes (media, window), percent of the whole PC
	MemUsed uint64     `json:"mem_used"`
	MemAll  uint64     `json:"mem_total"`
	AppMem  uint64     `json:"app_mem"` // working sets of this program and its children
	GPUs    []GPUStats `json:"gpus"`
	Nets    []NetStats `json:"nets"` // physical adapters that are up
}

// GPUStats comes from nvidia-smi (NVIDIA) or from the Windows counters (every other card, see gpuwin.go).
// A value of -1 means it is not reported.
type GPUStats struct {
	Source  string  `json:"source"` // "nvidia" or "windows"
	Vendor  uint32  `json:"vendor"`
	Copy    float64 `json:"copy"` // copy engine, Windows counters only
	Name     string  `json:"name"`
	Util     float64 `json:"util"`
	Enc      float64 `json:"enc"`
	Dec      float64 `json:"dec"`
	MemUsed  float64 `json:"mem_used_mb"`
	MemAll   float64 `json:"mem_total_mb"`
	Temp     float64 `json:"temp"`
	Power    float64 `json:"power_w"`
}

// NetStats: errors and discards count from program start, so old history does not alarm anybody.
type NetStats struct {
	Name     string  `json:"name"`
	Adapter  string  `json:"adapter"`
	LinkMbps float64 `json:"link_mbps"`
	InMbps   float64 `json:"in_mbps"`
	OutMbps  float64 `json:"out_mbps"`
	Errors   uint64  `json:"errors"`
	Discards uint64  `json:"discards"`
}

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
)

type sysMonitor struct {
	current atomic.Pointer[SysStats]
	gpuMu   sync.Mutex
	gpus    map[int]GPUStats
	gpuAt   time.Time
}

func startSysMonitor() *sysMonitor {
	s := &sysMonitor{gpus: map[int]GPUStats{}}
	go s.gpuLoop()
	go s.loop()
	return s
}

func ticks(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

func systemTimes() (idle, total uint64) {
	var i, k, u windows.Filetime
	procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	return ticks(i), ticks(k) + ticks(u) // kernel time includes idle time
}

func memory() (used, total uint64) {
	var m struct {
		Length, Load                                                                        uint32
		TotalPhys, AvailPhys, TotalPage, AvailPage, TotalVirtual, AvailVirtual, AvailExtend uint64
	}
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0
	}
	return m.TotalPhys - m.AvailPhys, m.TotalPhys
}

// processTree lists this process and everything it started.
func processTree() []uint32 {
	self := uint32(os.Getpid())
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return []uint32{self}
	}
	defer windows.CloseHandle(snap)
	children := map[uint32][]uint32{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		children[e.ParentProcessID] = append(children[e.ParentProcessID], e.ProcessID)
	}
	list, seen := []uint32{self}, map[uint32]bool{self: true}
	for i := 0; i < len(list); i++ {
		for _, c := range children[list[i]] {
			// Windows reuses process numbers: a "child" that is older than its parent only names a former
			// owner of that number and does not belong to this program.
			if !seen[c] && startedAt(c) >= startedAt(list[i]) {
				seen[c] = true
				list = append(list, c)
			}
		}
	}
	return list
}

// startedAt is the creation time of a process, 0 if it cannot be read.
func startedAt(pid uint32) uint64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var created, exited, k, u windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &k, &u) != nil {
		return 0
	}
	return ticks(created)
}

// processUse returns the CPU time used so far and the working set of one process.
func processUse(pid uint32) (cpu, mem uint64, ok bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, 0, false
	}
	defer windows.CloseHandle(h)
	var created, exited, k, u windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &k, &u) != nil {
		return 0, 0, false
	}
	var pm struct {
		CB, PageFaults                                              uint32
		PeakWorkingSet, WorkingSet, A, B, C, D, PageFile, PeakPages uintptr
	}
	pm.CB = uint32(unsafe.Sizeof(pm))
	procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pm)), uintptr(pm.CB))
	return ticks(k) + ticks(u), uint64(pm.WorkingSet), true
}

func cpuName() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return "CPU"
	}
	defer k.Close()
	v, _, err := k.GetStringValue("ProcessorNameString")
	if err != nil {
		return "CPU"
	}
	return strings.Join(strings.Fields(v), " ")
}

type netCounters struct{ in, out, errors, discards uint64 }

func (s *sysMonitor) loop() {
	name := cpuName()
	lastIdle, lastTotal := systemTimes()
	lastProc := map[uint32]uint64{}
	lastNet, firstNet := map[uint32]netCounters{}, map[uint32]netCounters{}
	last := time.Now()
	cards := adapters()
	counters, err := openGPUCounters()
	if err != nil {
		log.Printf("graphics counters: %v", err)
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for range tick.C {
		now := time.Now()
		secs := now.Sub(last).Seconds()
		last = now
		st := &SysStats{CPUName: name, Threads: runtime.NumCPU()}

		idle, total := systemTimes()
		busy := total - lastTotal
		if busy > 0 {
			st.CPU = 100 * float64(busy-min(idle-lastIdle, busy)) / float64(busy)
		}
		lastIdle, lastTotal = idle, total

		var appTicks uint64
		cur := map[uint32]uint64{}
		for _, pid := range processTree() {
			cpu, mem, ok := processUse(pid)
			if !ok {
				continue
			}
			cur[pid] = cpu
			st.AppMem += mem
			if before, had := lastProc[pid]; had && cpu >= before {
				appTicks += cpu - before
			}
		}
		lastProc = cur
		if busy > 0 {
			st.AppCPU = min(100, 100*float64(appTicks)/float64(busy))
		}
		st.MemUsed, st.MemAll = memory()

		ifs, _ := net.Interfaces()
		for _, i := range ifs {
			row := windows.MibIfRow2{InterfaceIndex: uint32(i.Index)}
			if windows.GetIfEntry2Ex(windows.MibIfTableNormal, &row) != nil {
				continue
			}
			if row.InterfaceAndOperStatusFlags&1 == 0 || row.OperStatus != 1 { // hardware adapters that are up
				continue
			}
			c := netCounters{row.InOctets, row.OutOctets, row.InErrors + row.OutErrors, row.InDiscards + row.OutDiscards}
			if _, had := firstNet[row.InterfaceIndex]; !had {
				firstNet[row.InterfaceIndex] = c
			}
			n := NetStats{Name: i.Name, Adapter: windows.UTF16ToString(row.Description[:]), LinkMbps: float64(row.TransmitLinkSpeed) / 1e6,
				Errors: c.errors - firstNet[row.InterfaceIndex].errors, Discards: c.discards - firstNet[row.InterfaceIndex].discards}
			if before, had := lastNet[row.InterfaceIndex]; had && secs > 0 && c.in >= before.in && c.out >= before.out {
				n.InMbps = float64(c.in-before.in) * 8 / 1e6 / secs
				n.OutMbps = float64(c.out-before.out) * 8 / 1e6 / secs
			}
			lastNet[row.InterfaceIndex] = c
			st.Nets = append(st.Nets, n)
		}

		s.gpuMu.Lock()
		if time.Since(s.gpuAt) < 4*time.Second {
			for i := 0; i < 8; i++ {
				if g, ok := s.gpus[i]; ok {
					st.GPUs = append(st.GPUs, g)
				}
			}
		}
		s.gpuMu.Unlock()
		// Cards nvidia-smi does not report come from the Windows counters. FVS_GPU_SOURCE=windows shows all of
		// them that way (for checking the counters against nvidia-smi).
		forced := os.Getenv("FVS_GPU_SOURCE") == "windows"
		if counters != nil {
			if forced {
				st.GPUs = nil
			}
			haveNvidia := len(st.GPUs) > 0
			for _, g := range counters.sample(cards) {
				if !(haveNvidia && g.Vendor == vendorNVIDIA) {
					st.GPUs = append(st.GPUs, g)
				}
			}
		}
		s.current.Store(st)
	}
}

func nvidiaSMI() string {
	if p, err := exec.LookPath("nvidia-smi.exe"); err == nil {
		return p
	}
	p := filepath.Join(os.Getenv("ProgramFiles"), "NVIDIA Corporation", "NVSMI", "nvidia-smi.exe")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// gpuLoop keeps one nvidia-smi running that prints a line per GPU every second.
func (s *sysMonitor) gpuLoop() {
	exe := nvidiaSMI()
	if exe == "" {
		return
	}
	for {
		cmd := exec.Command(exe, "--query-gpu=index,name,utilization.gpu,utilization.encoder,utilization.decoder,memory.used,memory.total,temperature.gpu,power.draw",
			"--format=csv,noheader,nounits", "-l", "1")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
		out, err := cmd.StdoutPipe()
		if err == nil && cmd.Start() == nil {
			attachJob(cmd)
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				if i, g, ok := parseGPU(sc.Text()); ok {
					s.gpuMu.Lock()
					s.gpus[i], s.gpuAt = g, time.Now()
					s.gpuMu.Unlock()
				}
			}
			cmd.Wait()
		}
		time.Sleep(10 * time.Second)
	}
}

func parseGPU(line string) (int, GPUStats, bool) {
	f := strings.Split(line, ",")
	if len(f) != 9 {
		return 0, GPUStats{}, false
	}
	num := func(k int) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(f[k]), 64)
		if err != nil {
			return -1
		}
		return v
	}
	i := int(num(0))
	return i, GPUStats{Source: "nvidia", Vendor: vendorNVIDIA, Copy: -1, Name: strings.TrimSpace(f[1]), Util: num(2), Enc: num(3), Dec: num(4), MemUsed: num(5), MemAll: num(6), Temp: num(7), Power: num(8)}, i >= 0
}
