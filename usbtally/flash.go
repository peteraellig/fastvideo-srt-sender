package usbtally

import (
	"bytes"
	"compress/zlib"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Writing a program with the loader every ESP32-S3 has in its ROM (Espressif: "Serial Protocol"). Packets are framed
// by 0xC0 (SLIP). Each command gets an answer with the same number, its last bytes tell whether it went well.

const (
	cmdSync         = 0x08
	cmdWriteReg     = 0x09
	cmdReadReg      = 0x0A
	cmdSpiParams    = 0x0B
	cmdSpiAttach    = 0x0D
	cmdDeflateBegin = 0x10
	cmdDeflateData  = 0x11
	cmdFlashMD5     = 0x13
	cmdSecurity     = 0x14

	chipS3    = 9
	blockSize = 0x400
	flashSize = 16 << 20

	// Of the three boards only the ESP32-S3-Matrix has its memory inside the chip, 4 MB; the chip has it noted down
	// (esptool: get_flash_cap). So nobody has to say which lamp it is.
	flashInside    = 0x60007050
	inside4MB      = 2
	flashSizeSmall = 4 << 20

	settingsOffset = 0x9000 // NVS, where the firmware keeps ID and unit
	settingsSize   = 0x5000
)

type loader struct {
	p   Port
	in  []byte
	log func(percent int)
}

func words(v ...uint32) []byte {
	b := make([]byte, 0, len(v)*4)
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, x)
	}
	return b
}

func slip(b []byte) []byte {
	out := append(make([]byte, 0, len(b)+16), 0xC0)
	for _, c := range b {
		switch c {
		case 0xC0:
			out = append(out, 0xDB, 0xDC)
		case 0xDB:
			out = append(out, 0xDB, 0xDD)
		default:
			out = append(out, c)
		}
	}
	return append(out, 0xC0)
}

// packet gives the next whole packet; text the chip writes between packets is passed over.
func (l *loader) packet(end time.Time) ([]byte, error) {
	buf := make([]byte, 1024)
	for {
		if a := bytes.IndexByte(l.in, 0xC0); a >= 0 {
			if n := bytes.IndexByte(l.in[a+1:], 0xC0); n == 0 {
				l.in = l.in[a+1:] // end of one and begin of the next
				continue
			} else if n > 0 {
				raw := l.in[a+1 : a+1+n]
				l.in = l.in[a+1+n:] // its end may be the begin of the next
				raw = bytes.ReplaceAll(raw, []byte{0xDB, 0xDC}, []byte{0xC0})
				return bytes.ReplaceAll(raw, []byte{0xDB, 0xDD}, []byte{0xDB}), nil
			}
		}
		if !time.Now().Before(end) {
			return nil, ErrSilent
		}
		n, err := l.p.Read(buf)
		if err != nil {
			return nil, err
		}
		l.in = append(l.in, buf[:n]...)
	}
}

func (l *loader) command(op byte, data []byte, check byte, answer int, wait time.Duration) (uint32, []byte, error) {
	head := []byte{0, op, 0, 0}
	binary.LittleEndian.PutUint16(head[2:], uint16(len(data)))
	if _, err := l.p.Write(slip(append(append(head, words(uint32(check))...), data...))); err != nil {
		return 0, nil, err
	}
	for end := time.Now().Add(wait); ; {
		b, err := l.packet(end)
		if err != nil {
			return 0, nil, err
		}
		if len(b) < 8 || b[0] != 1 || b[1] != op {
			continue
		}
		body := b[8:]
		if len(body) < answer+2 {
			return 0, nil, fmt.Errorf("the device refused step %#02x", op)
		}
		if body[answer] != 0 {
			return 0, nil, fmt.Errorf("the device refused step %#02x, reason %#02x", op, body[answer+1])
		}
		return binary.LittleEndian.Uint32(b[4:]), body[:answer], nil
	}
}

func (l *loader) writeReg(reg, value uint32) error {
	_, _, err := l.command(cmdWriteReg, words(reg, value, 0xFFFFFFFF, 0), 0, 0, time.Second)
	return err
}

// enter restarts the chip into its loader, with the control lines of the USB port.
func (l *loader) enter() error {
	for try := 0; try < 4; try++ {
		for _, s := range []struct{ dtr, rts bool }{{false, false}, {true, false}, {true, true}, {false, true}, {false, false}} {
			if err := l.p.Lines(s.dtr, s.rts); err != nil {
				return err
			}
			if s.dtr != s.rts || !s.dtr {
				time.Sleep(100 * time.Millisecond)
			}
		}
		for i := 0; i < 6; i++ {
			l.in = nil
			hello := append([]byte{7, 7, 0x12, 0x20}, bytes.Repeat([]byte{0x55}, 32)...)
			if _, _, err := l.command(cmdSync, hello, 0, 0, 150*time.Millisecond); err == nil {
				time.Sleep(50 * time.Millisecond)
				for { // it answers several times
					if _, err := l.packet(time.Now().Add(50 * time.Millisecond)); err != nil {
						break
					}
				}
				return nil
			} else if !errors.Is(err, ErrSilent) {
				return err
			}
		}
	}
	return errors.New("no way in: unplug it, hold BOOT while plugging it in, then try again")
}

// calm switches off the watchdogs: by USB they go on running in the loader and would end the writing.
func (l *loader) calm() error {
	const base = 0x60008000
	conf, _, err := l.command(cmdReadReg, words(base+0xB4), 0, 0, time.Second)
	if err != nil {
		return err
	}
	for _, r := range [][2]uint32{{0xB0, 0x50D83AA1}, {0x98, 0}, {0xB0, 0}, {0xB8, 0x8F1D312A}, {0xB4, conf | 1<<31}, {0xB8, 0}} {
		if err := l.writeReg(base+r[0], r[1]); err != nil {
			return err
		}
	}
	return nil
}

func (l *loader) write(offset uint32, data []byte, step func(done int)) error {
	for len(data)%4 != 0 {
		data = append(data[:len(data):len(data)], 0xFF)
	}
	var z bytes.Buffer
	w, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	w.Write(data)
	w.Close()
	packed := z.Bytes()
	erase := uint32((len(data) + blockSize - 1) / blockSize * blockSize)
	blocks := (len(packed) + blockSize - 1) / blockSize
	if _, _, err := l.command(cmdDeflateBegin, words(erase, uint32(blocks), blockSize, offset, 0), 0, 0, 40*time.Second); err != nil {
		return err
	}
	for i := 0; i < blocks; i++ {
		b := packed[i*blockSize : min((i+1)*blockSize, len(packed))]
		check := byte(0xEF)
		for _, c := range b {
			check ^= c
		}
		if _, _, err := l.command(cmdDeflateData, append(words(uint32(len(b)), uint32(i), 0, 0), b...), check, 0, 10*time.Second); err != nil {
			return err
		}
		step(len(data) * (i + 1) / blocks)
	}
	_, sum, err := l.command(cmdFlashMD5, words(offset, uint32(len(data)), 0, 0), 0, 32, 20*time.Second)
	if err != nil {
		return err
	}
	if want := md5.Sum(data); string(sum) != hex.EncodeToString(want[:]) {
		return errors.New("the program did not arrive whole, please try again")
	}
	return nil
}

// Flash writes the firmware and starts it; pick chooses it, small tells that the board is the ESP32-S3-Matrix. When
// pick refuses, the device keeps what it has. With fresh the settings of whatever ran before are cleared.
func Flash(name string, pick func(small bool) (Firmware, error), fresh bool, progress func(percent int)) error {
	p, err := Open(name)
	if err != nil {
		return err
	}
	defer p.Close()
	l := &loader{p: p}
	if err := l.enter(); err != nil {
		return err
	}
	// Whatever happens from here on, the chip is started again at the end.
	defer func() {
		p.Lines(false, true)
		time.Sleep(200 * time.Millisecond)
		p.Lines(false, false)
		time.Sleep(200 * time.Millisecond)
	}()
	_, info, err := l.command(cmdSecurity, nil, 0, 20, time.Second)
	if err != nil {
		return err
	}
	if chip := binary.LittleEndian.Uint32(info[12:]); chip != chipS3 {
		return errors.New("this is not an ESP32-S3")
	}
	if err := l.calm(); err != nil {
		return err
	}
	noted, _, err := l.command(cmdReadReg, words(flashInside), 0, 0, time.Second)
	if err != nil {
		return err
	}
	size, small := uint32(flashSize), noted>>27&7 == inside4MB
	if small {
		size = flashSizeSmall
	}
	f, err := pick(small)
	if err != nil {
		return err
	}
	if _, _, err := l.command(cmdSpiAttach, words(0, 0), 0, 0, 3*time.Second); err != nil {
		return err
	}
	if _, _, err := l.command(cmdSpiParams, words(0, size, 64<<10, 4<<10, 256, 0xFFFF), 0, 0, 3*time.Second); err != nil {
		return err
	}
	parts := f.parts
	if fresh {
		parts = append([]part{{settingsOffset, bytes.Repeat([]byte{0xFF}, settingsSize)}}, parts...)
	}
	total, before := 0, 0
	for _, x := range parts {
		total += len(x.data)
	}
	for _, x := range parts {
		if err := l.write(x.offset, x.data, func(done int) { progress(min(99, (before+done)*100/total)) }); err != nil {
			return err
		}
		before += len(x.data)
	}
	return nil
}
