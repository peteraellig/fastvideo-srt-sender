package talkback

// Opus through libopus (BSD), called directly from Go as in FastIntercom (core/opus.go), here 48 kHz stereo.
// One encoder or decoder per stream, never used by two goroutines at once.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	rate      = 48000
	frameSize = 960 // samples per channel in a packet: 20 ms
	maxPacket = 1275

	opusApplicationAudio = 2049
	opusSetBitrate       = 4002
	opusSetVBR           = 4006
)

var (
	opusOnce sync.Once
	opusErr  error
	opusProc = map[string]*windows.Proc{}
)

// loadOpus takes libopus-0.dll next to the program; go test finds it in third_party.
func loadOpus() error {
	opusOnce.Do(func() {
		exe, _ := os.Executable()
		wd, _ := os.Getwd()
		var dll *windows.DLL
		for _, dir := range []string{filepath.Dir(exe), filepath.Join(wd, "third_party", "opus"), filepath.Join(wd, "..", "third_party", "opus")} {
			var err error
			if dll, err = windows.LoadDLL(filepath.Join(dir, "libopus-0.dll")); err == nil {
				break
			}
			opusErr = fmt.Errorf("libopus-0.dll is missing or damaged, install the program again (%v)", err)
		}
		if dll == nil {
			return
		}
		opusErr = nil
		for _, name := range []string{"opus_encoder_create", "opus_encoder_destroy", "opus_encode_float", "opus_encoder_ctl",
			"opus_decoder_create", "opus_decoder_destroy", "opus_decode_float"} {
			p, err := dll.FindProc(name)
			if err != nil {
				opusErr = err
				return
			}
			opusProc[name] = p
		}
	})
	return opusErr
}

type encoder struct {
	st  uintptr
	out [maxPacket]byte
}

func newEncoder(kbps int) (*encoder, error) {
	if err := loadOpus(); err != nil {
		return nil, err
	}
	var e int32
	st, _, _ := opusProc["opus_encoder_create"].Call(rate, 2, opusApplicationAudio, uintptr(unsafe.Pointer(&e)))
	if st == 0 || e != 0 {
		return nil, fmt.Errorf("opus encoder: error %d", e)
	}
	opusProc["opus_encoder_ctl"].Call(st, opusSetBitrate, uintptr(kbps*1000))
	opusProc["opus_encoder_ctl"].Call(st, opusSetVBR, 1)
	return &encoder{st: st}, nil
}

// encode makes a packet of 20 ms (pairs left/right); it is valid until the next call.
func (o *encoder) encode(pcm []float32) ([]byte, error) {
	if len(pcm) != 2*frameSize {
		return nil, errors.New("opus: wrong frame size")
	}
	n, _, _ := opusProc["opus_encode_float"].Call(o.st, uintptr(unsafe.Pointer(&pcm[0])), frameSize, uintptr(unsafe.Pointer(&o.out[0])), maxPacket)
	if int32(n) < 0 {
		return nil, fmt.Errorf("opus encode: error %d", int32(n))
	}
	return o.out[:int32(n)], nil
}

func (o *encoder) close() { opusProc["opus_encoder_destroy"].Call(o.st) }

type decoder struct {
	st  uintptr
	out [2 * 5760]float32 // 120 ms, the longest packet
}

func newDecoder() (*decoder, error) {
	if err := loadOpus(); err != nil {
		return nil, err
	}
	var e int32
	st, _, _ := opusProc["opus_decoder_create"].Call(rate, 2, uintptr(unsafe.Pointer(&e)))
	if st == 0 || e != 0 {
		return nil, fmt.Errorf("opus decoder: error %d", e)
	}
	return &decoder{st: st}, nil
}

// decode returns pairs left/right, valid until the next call. An empty packet stands for a lost one: opus fills in.
func (o *decoder) decode(packet []byte) ([]float32, error) {
	var data *byte
	room := uintptr(len(o.out) / 2)
	if len(packet) > 0 {
		data = &packet[0]
	} else {
		room = frameSize
	}
	n, _, _ := opusProc["opus_decode_float"].Call(o.st, uintptr(unsafe.Pointer(data)), uintptr(len(packet)), uintptr(unsafe.Pointer(&o.out[0])), room, 0)
	if int32(n) < 0 {
		return nil, fmt.Errorf("opus decode: error %d", int32(n))
	}
	return o.out[:2*int32(n)], nil
}

func (o *decoder) close() { opusProc["opus_decoder_destroy"].Call(o.st) }
