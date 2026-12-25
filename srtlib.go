package main

// libsrt (Haivision, srt.dll next to the program, built by third_party\build-srt.cmd) without cgo: the functions
// are called through the DLL exports. Same file in fastvideo_sender_libsrt, fastvideo_receiver and srt_bridge
// (non-blocking sending and the socket in the handshake check are used by the bridge only).
//
// libsrt keeps its last error per OS thread, so every call that may fail runs with the goroutine locked to its
// thread and reads the error text on that same thread.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Socket options (srt.h, enum SRT_SOCKOPT of libsrt 1.5.7).
const (
	srtoSNDSYN     = 1 // bool: false = srt_sendmsg returns at once (error) instead of waiting for room
	srtoSNDBUF     = 5
	srtoMAXBW      = 16 // int64, bytes per second; 0 = INPUTBW (or its estimate) + OHEADBW
	srtoLATENCY    = 23 // int32 ms, sets the receiver and the peer latency
	srtoINPUTBW    = 24 // int64, bytes per second; 0 = estimated from what the program hands over
	srtoOHEADBW    = 25 // int32, percent over the input rate for retransmissions
	srtoPASSPHRASE = 26
	srtoPBKEYLEN   = 27
	srtoCONNTIMEO  = 36
	srtoMININPUTBW = 38 // int64, lower limit of the estimate
	srtoSTREAMID   = 46
	srtoTRANSTYPE  = 50 // int32, 0 = live
	srtoIPV6ONLY   = 54 // int32, 0 = a listener on [::] hears IPv4 as well
)

// Rejection reasons a listener can give (srt/access_control.h).
const (
	srtRejNotFound = 1404 // SRT_REJX_NOTFOUND: no tile has this stream ID
	srtRejConflict = 1409 // SRT_REJX_CONFLICT: another caller is connected
)

const srtsCONNECTED = 5 // srt_getsockstate

// Offsets in SRT_TRACEBSTATS (496 bytes), measured with the compiler from srt.h (MSVC x64).
const (
	bstatsSize         = 496
	bstPktSentTotal    = 8   // int64, including retransmissions
	bstPktRecvTotal    = 16  // int64
	bstPktSndLossTotal = 24  // int32, reported lost by the receiver
	bstPktRcvLossTotal = 28  // int32, found missing here
	bstPktRetransTotal = 32  // int32
	bstPktSndDropTotal = 64  // int32, too late to send: thrown away by the sender
	bstPktRcvDropTotal = 68  // int32, too late to play: given up by the receiver
	bstByteSentTotal   = 80  // uint64, including retransmissions
	bstByteRecvTotal   = 88  // uint64
	bstPktRcvRetrans   = 164 // int32, retransmitted packets received (since the start: stats are never cleared)
	bstMsRTT           = 328 // double
	bstMbpsMaxBW       = 352 // double, the sending limit
	bstMsSndBuf        = 372 // int32, unacknowledged time span
	bstMsSndTsbPdDelay = 376 // int32, latency the sender works with
	bstMsRcvBuf        = 388 // int32, undelivered time span
	bstMsRcvTsbPdDelay = 392 // int32, latency the receiver works with
)

var (
	srtDLL          = windows.NewLazyDLL(srtDLLPath())
	srtStartup      = srtDLL.NewProc("srt_startup")
	srtCleanupProc  = srtDLL.NewProc("srt_cleanup")
	srtCreate       = srtDLL.NewProc("srt_create_socket")
	srtSetFlag      = srtDLL.NewProc("srt_setsockflag")
	srtGetFlag      = srtDLL.NewProc("srt_getsockflag")
	srtConnect      = srtDLL.NewProc("srt_connect")
	srtBind         = srtDLL.NewProc("srt_bind")
	srtListenProc   = srtDLL.NewProc("srt_listen")
	srtAccept       = srtDLL.NewProc("srt_accept")
	srtListenCB     = srtDLL.NewProc("srt_listen_callback")
	srtSetReject    = srtDLL.NewProc("srt_setrejectreason")
	srtSendMsg2     = srtDLL.NewProc("srt_sendmsg2")
	srtRecvMsg      = srtDLL.NewProc("srt_recvmsg")
	srtClose        = srtDLL.NewProc("srt_close")
	srtBstats       = srtDLL.NewProc("srt_bstats")
	srtSockState    = srtDLL.NewProc("srt_getsockstate")
	srtLastError    = srtDLL.NewProc("srt_getlasterror_str")
	srtRejectStr    = srtDLL.NewProc("srt_rejectreason_str")
	srtRejectWhy    = srtDLL.NewProc("srt_getrejectreason")
	srtVersion      = srtDLL.NewProc("srt_getversion")
	srtSetLogLevel  = srtDLL.NewProc("srt_setloglevel")
	srtSetLogHandle = srtDLL.NewProc("srt_setloghandler")

	srtOnce    sync.Once
	srtInitErr error
)

func srtDLLPath() string {
	// next to the program, in bin\ (development copies), or third_party\srt\bin from the source folder (go test)
	for _, p := range []string{filepath.Join(exeDir(), "srt.dll"), filepath.Join(exeDir(), "bin", "srt.dll"),
		filepath.Join("third_party", "srt", "bin", "srt.dll")} {
		if _, err := os.Stat(p); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return filepath.Join(exeDir(), "srt.dll")
}

// srtLogCallback passes libsrt's own messages (warnings and errors) into our log.
var srtLogCallback = syscall.NewCallback(func(opaque, level, file, line, area, message uintptr) uintptr {
	if text := strings.TrimSpace(cString(message)); text != "" {
		log.Printf("libsrt: %s", text)
		if hook := srtLogHook.Load(); hook != nil {
			(*hook)(text)
		}
	}
	return 0
})

// srtLogHook sees every libsrt message as well. It runs on libsrt's own threads, sometimes while libsrt holds its
// locks: it must not wait for anything (hand the text on through a channel).
var srtLogHook atomic.Pointer[func(string)]

// srtCleanup ends libsrt (its threads) before the program exits; nothing may use SRT afterwards.
func srtCleanup() {
	if srtInitErr == nil && srtDLL.Load() == nil {
		srtSetLogHandle.Call(0, 0)
		srtCleanupProc.Call()
	}
}

// srtVersionText: the version of the loaded libsrt, e.g. "1.5.7" ("" before srt.dll could be loaded).
func srtVersionText() string {
	if srtInit() != nil {
		return ""
	}
	v, _, _ := srtVersion.Call()
	return fmt.Sprintf("%d.%d.%d", v>>16&0xff, v>>8&0xff, v&0xff)
}

func srtInit() error {
	srtOnce.Do(func() {
		if err := srtDLL.Load(); err != nil {
			srtInitErr = fmt.Errorf("srt.dll: %v", err)
			return
		}
		if r, _, _ := srtStartup.Call(); int32(r) < 0 {
			srtInitErr = errors.New("srt_startup failed")
			return
		}
		srtSetLogHandle.Call(0, srtLogCallback)
		srtSetLogLevel.Call(4) // LOG_WARNING
		v, _, _ := srtVersion.Call()
		log.Printf("libsrt %d.%d.%d loaded from %s", v>>16&0xff, v>>8&0xff, v&0xff, srtDLL.Name)
	})
	return srtInitErr
}

// cString reads a C string owned by libsrt (as *byte, without go vet's uintptr conversion warning).
func cString(p uintptr) string {
	if p == 0 {
		return ""
	}
	return windows.BytePtrToString(*(**byte)(unsafe.Pointer(&p)))
}

// srtError: the last libsrt error of this thread (the caller holds runtime.LockOSThread).
func srtError(what string) error {
	r, _, _ := srtLastError.Call()
	return fmt.Errorf("%s: %s", what, cString(r))
}

// ---- socket ----

type srtSocket int32

func newSRTSocket() (srtSocket, error) {
	if err := srtInit(); err != nil {
		return -1, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, _, _ := srtCreate.Call()
	if int32(r) < 0 {
		return -1, srtError("srt_create_socket")
	}
	return srtSocket(int32(r)), nil
}

func (s srtSocket) setInt32(opt int, v int32) error { return s.setRaw(opt, unsafe.Pointer(&v), 4) }
func (s srtSocket) setInt64(opt int, v int64) error { return s.setRaw(opt, unsafe.Pointer(&v), 8) }

func (s srtSocket) setString(opt int, v string) error {
	if v == "" {
		return nil
	}
	b := []byte(v)
	return s.setRaw(opt, unsafe.Pointer(&b[0]), len(b))
}

func (s srtSocket) setRaw(opt int, p unsafe.Pointer, n int) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := srtSetFlag.Call(uintptr(s), uintptr(opt), uintptr(p), uintptr(n)); int32(r) < 0 {
		return srtError(fmt.Sprintf("option %d", opt))
	}
	return nil
}

func (s srtSocket) getString(opt int) string {
	var b [520]byte
	n := int32(len(b))
	if r, _, _ := srtGetFlag.Call(uintptr(s), uintptr(opt), uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n))); int32(r) < 0 || n < 0 || int(n) > len(b) {
		return ""
	}
	return strings.TrimRight(string(b[:n]), "\x00")
}

func (s srtSocket) close() { srtClose.Call(uintptr(s)) }

// srtOptions: what both sides of a connection set before it exists.
type srtOptions struct {
	LatencyMs  int
	StreamID   string // caller
	Passphrase string // caller; a listener sets it per call (srtListen check)
	KeyLen     int    // caller with passphrase: 16, 24 or 32; the listener takes it from the handshake
	SndBuf     int    // bytes, 0 = libsrt default (8192 packets, ~12 MB)
}

func (s srtSocket) apply(o srtOptions) error {
	set := []error{
		s.setInt32(srtoTRANSTYPE, 0), // live; first, it resets the other options to the live defaults
		s.setInt32(srtoLATENCY, int32(o.LatencyMs)),
		s.setInt32(srtoCONNTIMEO, 3000),
		s.setString(srtoSTREAMID, o.StreamID),
	}
	if o.SndBuf > 0 {
		set = append(set, s.setInt32(srtoSNDBUF, int32(o.SndBuf)))
	}
	if o.Passphrase != "" {
		set = append(set, s.setString(srtoPASSPHRASE, o.Passphrase))
		if o.KeyLen == 24 || o.KeyLen == 32 {
			set = append(set, s.setInt32(srtoPBKEYLEN, int32(o.KeyLen)))
		}
	}
	return errors.Join(set...)
}

// ---- addresses ----

// resolve: IP literal or name, IPv4 first (listeners such as vMix often hear on IPv4 only).
func resolve(host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip, nil
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("cannot resolve %s", host)
	}
	for _, c := range ips {
		if c.To4() != nil {
			return c, nil
		}
	}
	return ips[0], nil
}

func sockaddr(ip net.IP, port int) []byte {
	if v4 := ip.To4(); v4 != nil {
		b := make([]byte, 16) // sockaddr_in
		binary.LittleEndian.PutUint16(b[0:], 2)
		binary.BigEndian.PutUint16(b[2:], uint16(port))
		copy(b[4:8], v4)
		return b
	}
	b := make([]byte, 28) // sockaddr_in6, AF_INET6 = 23 on Windows
	binary.LittleEndian.PutUint16(b[0:], 23)
	binary.BigEndian.PutUint16(b[2:], uint16(port))
	copy(b[8:24], ip.To16())
	return b
}

// sockaddrString reads a sockaddr written by libsrt.
func sockaddrString(p uintptr) string {
	if p == 0 {
		return ""
	}
	return sockaddrText((*(**[28]byte)(unsafe.Pointer(&p)))[:])
}

func sockaddrText(b []byte) string {
	port := int(binary.BigEndian.Uint16(b[2:]))
	switch binary.LittleEndian.Uint16(b[0:]) {
	case 2:
		return targetAddr(net.IP(b[4:8]).String(), port)
	case 23:
		ip := net.IP(append([]byte(nil), b[8:24]...))
		if v4 := ip.To4(); v4 != nil {
			ip = v4 // IPv4 caller on a dual-stack listener
		}
		return targetAddr(ip.String(), port)
	}
	return ""
}

// ---- connection ----

// srtConn is one live SRT connection. Read and Write may run in different goroutines; Close ends both.
type srtConn struct {
	sock srtSocket
	peer string
	once sync.Once
}

// Read blocks until a message (up to 1316 bytes in live mode) arrives or the connection ends.
func (c *srtConn) Read(b []byte) (int, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, _, _ := srtRecvMsg.Call(uintptr(c.sock), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	if int32(r) < 0 {
		return 0, srtError("receive")
	}
	return int(int32(r)), nil
}

// Write hands one message (up to 1316 bytes) to libsrt; it paces the packets itself.
func (c *srtConn) Write(b []byte) (int, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := srtSendMsg2.Call(uintptr(c.sock), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0); int32(r) < 0 {
		return 0, srtError("send")
	}
	return len(b), nil
}

func (c *srtConn) Close() error {
	c.once.Do(c.sock.close)
	return nil
}

func (c *srtConn) Peer() string { return c.peer }

// SetSendNonBlocking: Write no longer waits when the send buffer is full but fails at once (one slow receiver must
// not hold up the others).
func (c *srtConn) SetSendNonBlocking() error { return c.sock.setInt32(srtoSNDSYN, 0) }

func (c *srtConn) Connected() bool {
	r, _, _ := srtSockState.Call(uintptr(c.sock))
	return int32(r) == srtsCONNECTED
}

// SetRate: libsrt sends at most input rate + 25 % (room for retransmissions). CBR: the input rate is the fixed
// transport rate; VBR: libsrt estimates it, not below the transport rate. FVS_SRT_MAXBW (bytes per second,
// -1 = libsrt's 1 Gbit/s ceiling) replaces this, only for comparisons in tests. Returns a text for the log.
func (c *srtConn) SetRate(cbr bool, rate float64) (string, error) {
	if v, err := strconv.ParseInt(os.Getenv("FVS_SRT_MAXBW"), 10, 64); err == nil {
		return "MAXBW " + strconv.FormatInt(v, 10) + " B/s (FVS_SRT_MAXBW)", c.sock.setInt64(srtoMAXBW, v)
	}
	set := []error{c.sock.setInt64(srtoMAXBW, 0), c.sock.setInt32(srtoOHEADBW, 25)}
	text := strconv.FormatFloat(rate*8/1e6, 'f', 1, 64) + " Mbit/s + 25 %"
	if cbr {
		set = append(set, c.sock.setInt64(srtoINPUTBW, int64(rate)))
	} else {
		set = append(set, c.sock.setInt64(srtoINPUTBW, 0), c.sock.setInt64(srtoMININPUTBW, int64(rate)))
		text = "estimated input rate (at least " + text + ")"
	}
	return text, errors.Join(set...)
}

// srtStats is the part of SRT_TRACEBSTATS the tiles show (totals since the connection started).
type srtStats struct {
	pktSent, pktSndLoss, pktRetrans, pktSndDrop, bytesSent   uint64
	pktRecv, pktRcvLoss, pktRcvDrop, pktRcvRetrans, bytesRecv uint64
	rttMs, maxMbps                                            float64
	sndBufMs, rcvBufMs                                        int
	sndTsbPdMs, rcvTsbPdMs                                    int // latency in use on each side
}

func (c *srtConn) Stats() (srtStats, bool) {
	var buf [bstatsSize / 8]uint64 // 8-byte aligned
	if r, _, _ := srtBstats.Call(uintptr(c.sock), uintptr(unsafe.Pointer(&buf[0])), 0); int32(r) < 0 {
		return srtStats{}, false
	}
	b := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), bstatsSize)
	i32 := func(o int) uint64 { return uint64(max(int32(binary.LittleEndian.Uint32(b[o:])), 0)) }
	u64 := func(o int) uint64 { return binary.LittleEndian.Uint64(b[o:]) }
	f64 := func(o int) float64 { return *(*float64)(unsafe.Pointer(&b[o])) }
	return srtStats{
		pktSent: u64(bstPktSentTotal), pktSndLoss: i32(bstPktSndLossTotal), pktRetrans: i32(bstPktRetransTotal),
		pktSndDrop: i32(bstPktSndDropTotal), bytesSent: u64(bstByteSentTotal),
		pktRecv: u64(bstPktRecvTotal), pktRcvLoss: i32(bstPktRcvLossTotal), pktRcvDrop: i32(bstPktRcvDropTotal),
		pktRcvRetrans: i32(bstPktRcvRetrans), bytesRecv: u64(bstByteRecvTotal),
		rttMs: f64(bstMsRTT), maxMbps: f64(bstMbpsMaxBW),
		sndBufMs: int(i32(bstMsSndBuf)), rcvBufMs: int(i32(bstMsRcvBuf)),
		sndTsbPdMs: int(i32(bstMsSndTsbPdDelay)), rcvTsbPdMs: int(i32(bstMsRcvTsbPdDelay)),
	}, true
}

// ---- caller ----

// dialError says once what went wrong; libsrt names it twice, as last error and as reason of the rejection.
func dialError(peer, last, reason string) error {
	if reason == "Connection timeout" || strings.HasSuffix(last, "timed out") {
		return fmt.Errorf("no answer from %s", peer)
	}
	if reason == "" {
		reason = strings.TrimPrefix(last, "Connection setup failure: ")
	}
	return fmt.Errorf("%s: %s", peer, reason)
}

// srtDial calls the listener at host:port. Closing quit while it waits (up to 3 s) ends the attempt.
func srtDial(host string, port int, o srtOptions, quit <-chan struct{}) (*srtConn, error) {
	ip, err := resolve(host)
	if err != nil {
		return nil, err
	}
	sock, err := newSRTSocket()
	if err != nil {
		return nil, err
	}
	c := &srtConn{sock: sock, peer: targetAddr(ip.String(), port)}
	if err := sock.apply(o); err != nil {
		c.Close()
		return nil, err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-quit:
			c.Close()
		case <-done:
		}
	}()
	sa := sockaddr(ip, port)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := srtConnect.Call(uintptr(sock), uintptr(unsafe.Pointer(&sa[0])), uintptr(len(sa))); int32(r) < 0 {
		last, _, _ := srtLastError.Call()
		reason := ""
		if why, _, _ := srtRejectWhy.Call(uintptr(sock)); why > 1 { // 0 unknown, 1 system error
			txt, _, _ := srtRejectStr.Call(why)
			reason = cString(txt)
		}
		err := dialError(c.peer, cString(last), reason)
		c.Close()
		return nil, err
	}
	return c, nil
}

// ---- listener ----

// srtListener waits for callers. check runs in the handshake, before the connection exists: it gets the caller's
// stream ID and address and returns the passphrase this call needs ("" = none) or a rejection reason (0 = accept).
type srtListener struct {
	sock  srtSocket
	addr  string
	id    uintptr
	check func(streamID, peer string) (passphrase string, reject int)
	// checkSock, when set, is used instead of check: it also gets the new socket, the number srt_accept returns
	// later and libsrt's log names ("@<socket>: ...") when it turns the call away itself (passphrase).
	checkSock func(sock srtSocket, streamID, peer string) (passphrase string, reject int)
	once      sync.Once
}

var (
	srtListenMu   sync.Mutex
	srtListeners  = map[uintptr]*srtListener{}
	srtListenNext uintptr
)

var srtListenCallback = syscall.NewCallback(func(opaque, ns, hsVersion, peer, streamID uintptr) uintptr {
	srtListenMu.Lock()
	l := srtListeners[opaque]
	srtListenMu.Unlock()
	sock := srtSocket(int32(ns))
	if l == nil {
		srtSetReject.Call(uintptr(sock), srtRejNotFound)
		return ^uintptr(0)
	}
	var pass string
	var reject int
	if l.checkSock != nil {
		pass, reject = l.checkSock(sock, cString(streamID), sockaddrString(peer))
	} else {
		pass, reject = l.check(cString(streamID), sockaddrString(peer))
	}
	if reject == 0 && pass != "" && sock.setString(srtoPASSPHRASE, pass) != nil {
		reject = srtRejNotFound
	}
	if reject != 0 {
		srtSetReject.Call(uintptr(sock), uintptr(reject))
		return ^uintptr(0) // -1: turned away
	}
	return 0
})

// srtListen opens a listener on host:port; empty host = all interfaces, IPv4 and IPv6.
func srtListen(host string, port int, o srtOptions, check func(streamID, peer string) (string, int)) (*srtListener, error) {
	return srtListenWith(host, port, o, &srtListener{check: check})
}

// srtListenSock is srtListen with a check that also gets the new socket (see srtListener.checkSock).
func srtListenSock(host string, port int, o srtOptions, check func(sock srtSocket, streamID, peer string) (string, int)) (*srtListener, error) {
	return srtListenWith(host, port, o, &srtListener{checkSock: check})
}

func srtListenWith(host string, port int, o srtOptions, l *srtListener) (*srtListener, error) {
	ip := net.IPv6unspecified
	if host != "" {
		var err error
		if ip, err = resolve(host); err != nil {
			return nil, err
		}
	}
	sock, err := newSRTSocket()
	if err != nil {
		return nil, err
	}
	l.sock, l.addr = sock, targetAddr(host, port)
	o.StreamID, o.Passphrase = "", ""
	if err := sock.apply(o); err != nil {
		sock.close()
		return nil, err
	}
	if ip.To4() == nil {
		sock.setInt32(srtoIPV6ONLY, 0)
	}
	srtListenMu.Lock()
	srtListenNext++
	l.id = srtListenNext
	srtListeners[l.id] = l
	srtListenMu.Unlock()
	sa := sockaddr(ip, port)
	err = func() error {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if r, _, _ := srtListenCB.Call(uintptr(sock), srtListenCallback, l.id); int32(r) < 0 {
			return srtError("listen callback")
		}
		if r, _, _ := srtBind.Call(uintptr(sock), uintptr(unsafe.Pointer(&sa[0])), uintptr(len(sa))); int32(r) < 0 {
			return srtError("bind " + l.addr)
		}
		if r, _, _ := srtListenProc.Call(uintptr(sock), 8); int32(r) < 0 {
			return srtError("listen " + l.addr)
		}
		return nil
	}()
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Accept blocks until a caller passed check and the handshake is done, or the listener closes.
func (l *srtListener) Accept() (*srtConn, string, error) {
	var sa [128]byte
	n := int32(len(sa))
	runtime.LockOSThread()
	r, _, _ := srtAccept.Call(uintptr(l.sock), uintptr(unsafe.Pointer(&sa[0])), uintptr(unsafe.Pointer(&n)))
	var err error
	if int32(r) < 0 {
		err = srtError("accept on " + l.addr)
	}
	runtime.UnlockOSThread()
	if err != nil {
		return nil, "", err
	}
	sock := srtSocket(int32(r))
	return &srtConn{sock: sock, peer: sockaddrText(sa[:28])}, sock.getString(srtoSTREAMID), nil
}

func (l *srtListener) Close() {
	l.once.Do(func() {
		l.sock.close()
		srtListenMu.Lock()
		delete(srtListeners, l.id)
		srtListenMu.Unlock()
	})
}
