package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The C++ media process sits next to this program (bin\ in the development copy).
func mediaExe() string {
	for _, p := range []string{filepath.Join(exeDir(), "sender-media.exe"), filepath.Join(exeDir(), "bin", "sender-media.exe")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := filepath.Abs(filepath.Join("bin", "sender-media.exe")); err == nil {
		if _, err := os.Stat(p); err == nil {
			return p // go test, run in the source folder
		}
	}
	return filepath.Join(exeDir(), "sender-media.exe")
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// ---- job object: media processes end with this program, even after a crash ----

var job windows.Handle

func initJob() {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		log.Printf("job object: %v", err)
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		log.Printf("job object limits: %v", err)
		windows.CloseHandle(h)
		return
	}
	job = h
}

func command(args ...string) *exec.Cmd {
	cmd := exec.Command(mediaExe(), args...)
	cmd.Dir = filepath.Dir(mediaExe())
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return cmd
}

func attachJob(cmd *exec.Cmd) {
	if job == 0 || cmd.Process == nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		windows.AssignProcessToJobObject(job, h)
		windows.CloseHandle(h)
	}
}

// runJSON runs a one-shot command (--probe, --list-sdi) and decodes its stdout.
func runJSON(v any, timeout time.Duration, args ...string) error {
	cmd := command(args...)
	var errText strings.Builder
	cmd.Stderr = &errText
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	attachJob(cmd)
	timer := time.AfterFunc(timeout, func() { cmd.Process.Kill() })
	defer timer.Stop()
	b, _ := io.ReadAll(out)
	werr := cmd.Wait()
	if err := json.Unmarshal(b, v); err != nil {
		if werr != nil {
			return fmt.Errorf("%v %s", werr, lastLine(errText.String()))
		}
		return fmt.Errorf("unexpected answer from the media process: %v", err)
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// ---- probe and device list ----

type EncoderProbe struct {
	Name     string  `json:"name"`
	Codec    string  `json:"codec"`
	Backend  string  `json:"backend"`
	Open     bool    `json:"open"`
	CBR      bool    `json:"cbr"`
	Kbps     int     `json:"kbps"`
	EncodeMs float64 `json:"encode_ms"`
	Sessions int     `json:"sessions"`
	Usable   bool    `json:"usable"`
	Error    string  `json:"error"`
}

type Probe struct {
	Version  string         `json:"version"`
	Encoders []EncoderProbe `json:"encoders"`
	Decoders []struct {
		Name string `json:"name"`
		OK   bool   `json:"ok"`
	} `json:"decoders"`
}

var encoderNames = map[string]map[string]string{
	"h264": {"nvidia": "h264_nvenc", "intel": "h264_qsv", "software": "libopenh264"},
	"hevc": {"nvidia": "hevc_nvenc", "intel": "hevc_qsv", "software": "libkvazaar"},
}

// resolve picks the encoder for a tile. "auto" takes the first usable one: NVIDIA, Intel, software.
func (p *Probe) resolve(codec, backend string) (string, error) {
	if p == nil {
		return "", errors.New("the encoder check is still running")
	}
	order := []string{backend}
	if backend == "auto" {
		order = []string{"nvidia", "intel", "software"}
	}
	for _, b := range order {
		name := encoderNames[codec][b]
		for _, e := range p.Encoders {
			if e.Name == name && e.Usable {
				return name, nil
			}
		}
	}
	if backend == "auto" {
		return "", fmt.Errorf("no encoder on this PC keeps CBR for %s", codecLabel(codec))
	}
	for _, e := range p.Encoders {
		if e.Name == encoderNames[codec][backend] && e.Error != "" {
			return "", fmt.Errorf("%s: %s", e.Name, e.Error)
		}
	}
	return "", fmt.Errorf("%s is not usable on this PC", encoderNames[codec][backend])
}

func codecLabel(c string) string {
	if c == "hevc" {
		return "H.265"
	}
	return "H.264"
}

type SDIDevice struct {
	Port    int    `json:"port"`
	Name    string `json:"name"`
	Capture bool   `json:"capture"`
}

// ---- running send process for one input ----

type mediaFrame struct {
	kind, ch int
	data     []byte
}

// mediaProcess runs "--send" for one input and keeps it running until stop.
type mediaProcess struct {
	source        string
	args          []string
	streamMu      sync.Mutex     // held while a process starts, so no change of the tiles falls in between
	streams       map[int]string // send process: the tiles it runs (--stream text by tile number)
	onTS          func(ch int, b []byte)
	mu            sync.Mutex
	status        json.RawMessage
	jpeg          []byte
	seq           uint64          // number of the picture in jpeg
	levels        json.RawMessage // sound peaks since the picture before (kind 4, sent right before each picture)
	pictureLevels json.RawMessage // the levels that came with the picture in jpeg
	err           string
	quit          chan struct{}
	done          chan struct{}
	tallyMu       sync.Mutex
	tally         int // light of the camera, for an NDI source (nditally.go)
	inMu          sync.Mutex
	in            io.WriteCloser // stdin of the running process (receive mode pipes TS into it)
	starts        atomic.Uint64  // process starts; a receiving tile asks for a key picture after each (keyreq.go)
	keyWanted     atomic.Uint64  // the decoder threw away a backlog and needs a key picture (kind 5, since 0.2.5)
	hang          atomic.Pointer[hangWatch] // of the running process (hang.go)
	hangAt        time.Time                 // last restart because of a hang (loop only)
}

// startMedia: after (may be nil) is closed when what is still stopping has ended (stopList).
func startMedia(source string, args []string, streams map[int]string, onTS func(int, []byte), after <-chan struct{}) *mediaProcess {
	m := &mediaProcess{source: source, args: args, streams: streams, onTS: onTS, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(m.done)
		if waitFor(after, m.quit) {
			m.loop()
		}
	}()
	return m
}

// setStreams switches tiles on, off or over in the running process (0.2.14). Before, the process was started again and
// all tiles on the same input lost about a second.
func (m *mediaProcess) setStreams(want map[int]string) {
	m.streamMu.Lock()
	defer m.streamMu.Unlock()
	for _, line := range streamCommands(m.streams, want) {
		m.feed([]byte(line + "\n")) // not running: the next start takes the new tiles
	}
	m.streams = want
}

func (m *mediaProcess) stop() {
	close(m.quit)
	<-m.done
}

// keyEvents: how often the process was started or asked for a key picture; each change makes the receiving tile
// ask the sender for one.
func (m *mediaProcess) keyEvents() uint64 { return m.starts.Load() + m.keyWanted.Load() }

// feed writes bytes to the stdin of the running process; while it is (re)starting the bytes are dropped.
func (m *mediaProcess) feed(b []byte) error {
	m.inMu.Lock()
	w := m.in
	m.inMu.Unlock()
	if w == nil {
		return nil
	}
	_, err := w.Write(b)
	return err
}

func (m *mediaProcess) setStdin(w io.WriteCloser) {
	m.inMu.Lock()
	m.in = w
	m.inMu.Unlock()
}

// picture returns the latest preview, its number and the sound levels that came with it.
func (m *mediaProcess) picture() ([]byte, uint64, json.RawMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jpeg, m.seq, m.pictureLevels
}

// Numbers rise across all processes, also after a restart. previewWait is closed and replaced on every picture.
var (
	previewNumber atomic.Uint64
	previewMu     sync.Mutex
	previewWait   = make(chan struct{})
)

func previewArrived() {
	previewMu.Lock()
	close(previewWait)
	previewWait = make(chan struct{})
	previewMu.Unlock()
}

func nextPreview() <-chan struct{} {
	previewMu.Lock()
	defer previewMu.Unlock()
	return previewWait
}

func (m *mediaProcess) snapshot() (json.RawMessage, []byte, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status, m.jpeg, m.err
}

// A process that fails right away with the same error again and again (e.g. "Invalid SDI port", 155 times in one log)
// fills the log. From the 3rd identical quick failure on, the tries are no longer logged one by one; the tile shows the
// error. The restart itself stays as fast as before (Peter 2026-12-06: keeping the output on air comes first - a slower
// retry was tried and taken back): every 3 s, after a long run at once.
const (
	quickFail     = 30 * time.Second // shorter runs count as "failed right away"
	sameFailQuiet = 3                // identical quick failures in a row before the tries are logged no more
)

func (m *mediaProcess) loop() {
	var lastMsg string
	same := 0 // identical quick failures in a row
	for {
		start := time.Now()
		err := m.runOnce(same >= sameFailQuiet)
		msg := "the media process ended"
		if err != nil {
			msg = err.Error()
		}
		quick := time.Since(start) < quickFail
		if quick && msg == lastMsg {
			same++
		} else {
			if same >= sameFailQuiet {
				log.Printf("media %s: the same error came %d times in a row before this", m.source, same)
			}
			same, lastMsg = 1, msg
		}
		m.mu.Lock()
		m.err = msg
		m.status = nil
		m.mu.Unlock()
		select {
		case <-m.quit:
			return
		default:
		}
		switch {
		case same < sameFailQuiet:
			log.Printf("media %s ended: %s", m.source, msg)
		case same == sameFailQuiet:
			log.Printf("media %s ended: %s - %d times in a row; it keeps being restarted every 3 s, the next tries are not logged until the error changes", m.source, msg, same)
		}
		// Restart: quickly after a long run, after 3 s when it fails right away.
		wait := 3 * time.Second
		if !quick {
			wait = 500 * time.Millisecond
		}
		select {
		case <-m.quit:
			return
		case <-time.After(wait):
		}
	}
}

func (m *mediaProcess) runOnce(quiet bool) error {
	m.streamMu.Lock()
	starting := true
	started := func() {
		if starting {
			starting = false
			m.streamMu.Unlock()
		}
	}
	defer started()
	args := append([]string{}, m.args...)
	for ch := 1; ch <= 8; ch++ {
		if s := m.streams[ch]; s != "" {
			args = append(args, "--stream", s)
		}
	}
	shown := strings.Join(args, " ")
	if previewMap != "" {
		args = append(args, "--preview-map", previewMap)
	}
	cmd := command(args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("the media process could not start: %v", err)
	}
	attachJob(cmd)
	m.setStdin(stdin)
	m.tallyAgain()
	started()
	m.starts.Add(1)
	defer m.setStdin(nil)
	if !quiet {
		log.Printf("media %s started: %s", m.source, shown)
	}
	var lastErr string
	var errMu sync.Mutex
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			isErr := strings.HasPrefix(line, "ERROR ")
			// quiet retry: the error line is the known one (a different one is logged by loop, the message changes)
			if !quiet || !isErr {
				log.Printf("media %s: %s", m.source, line)
			}
			if isErr {
				errMu.Lock()
				lastErr = strings.TrimPrefix(line, "ERROR ")
				errMu.Unlock()
			}
		}
	}()
	stopped := make(chan struct{})
	go func() {
		select {
		case <-m.quit:
			stdin.Close() // the media process ends when stdin closes
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				cmd.Process.Kill()
			}
		case <-stopped:
		}
	}()
	// A process that hangs is ended here, loop starts a new one (hang.go).
	watch := newHangWatch()
	m.hang.Store(watch)
	hung := make(chan string, 1)
	lastHang := m.hangAt
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-t.C:
			}
			if why := watch.tick(!lastHang.IsZero() && time.Since(lastHang) < hangSpareOthers); why != "" {
				hung <- why
				cmd.Process.Kill()
				return
			}
		}
	}()
	rerr := m.read(bufio.NewReaderSize(stdout, 1<<20))
	close(stopped)
	cmd.Process.Kill()
	werr := cmd.Wait()
	select {
	case why := <-hung:
		m.hangAt = time.Now()
		return errors.New(why)
	default:
	}
	errMu.Lock()
	defer errMu.Unlock()
	if lastErr != "" {
		return errors.New(lastErr)
	}
	if werr != nil {
		return crashText(werr)
	}
	if rerr != nil && rerr != io.EOF {
		return rerr
	}
	return errors.New("the media process ended")
}

// crashText names a crash exit code (NTSTATUS 0xC...): "exit status 3221225477" said nothing. The media process normally
// writes the details itself (crash_report.h, an ERROR line, which wins over this); this covers what it cannot catch.
func crashText(err error) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	code := uint32(ee.ExitCode())
	if code&0xC0000000 != 0xC0000000 {
		return err
	}
	name := map[uint32]string{
		0xC0000005: "access violation", 0xC00000FD: "stack overflow", 0xC0000374: "heap corrupted",
		0xC0000409: "fast fail / stack buffer overrun", 0xC0000135: "a DLL is missing", 0xC0000142: "a DLL could not start",
	}[code]
	if name != "" {
		name = ", " + name
	}
	return fmt.Errorf("the media process crashed (0x%08X%s)", code, name)
}

func (m *mediaProcess) read(r *bufio.Reader) error {
	head := make([]byte, 12)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			return err
		}
		if string(head[:4]) != "FVS1" {
			return errors.New("media pipe out of step")
		}
		size := binary.BigEndian.Uint32(head[8:])
		if size > 16<<20 {
			return errors.New("media pipe: frame too large")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return err
		}
		switch head[4] {
		case 1:
			if m.onTS != nil {
				m.onTS(int(head[5]), data)
			}
		case 2:
			m.mu.Lock()
			m.jpeg, m.seq = data, previewNumber.Add(1)
			m.pictureLevels, m.levels = m.levels, nil
			m.mu.Unlock()
			previewArrived()
		case 4:
			m.mu.Lock()
			m.levels = data
			m.mu.Unlock()
		case 5:
			m.keyWanted.Add(1)
		case 3:
			if h := m.hang.Load(); h != nil {
				h.status(data)
			}
			m.mu.Lock()
			m.status = data
			m.err = ""
			m.mu.Unlock()
		}
	}
}
