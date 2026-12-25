package camnet

import (
	"bytes"
	"encoding/binary"
)

// visca follows what one controller tells one camera, only as far as needed for the safety stop: is the camera being
// driven, and how is it stopped. Two ways of writing exist: the bare message (8x ... FF) and, on port 52381, the
// message behind a header of 8 bytes: type u16 | length u16 | sequence number u32.
//
// The stop commands of the studio take sequence numbers of their own. So that the numbers of the controller go on
// without a double one, everything after that is moved by the count of own commands, and the answers are moved back.
type visca struct {
	headed bool
	seq    uint32 // last one sent to the camera
	shift  uint32
	own    map[uint32]bool // sequence numbers of own commands, whose answers the controller must not get
	addr   byte            // 0x81 for the first camera of a chain, usual over IP
	drives [3]bool         // pan/tilt, zoom, focus
}

const (
	viscaHead    = 8
	viscaCommand = 0x0100
	viscaReset   = 0x0200
)

func viscaSplit(b []byte) (msg []byte, headed bool) {
	if len(b) > viscaHead && (b[0] == 1 || b[0] == 2) && int(binary.BigEndian.Uint16(b[2:])) == len(b)-viscaHead {
		return b[viscaHead:], true
	}
	return b, false
}

// look reads the messages; starts = one of them sets the camera moving until it is stopped.
func (v *visca) look(msg []byte) (next [3]bool, starts bool) {
	next = v.drives
	for len(msg) > 0 {
		n := bytes.IndexByte(msg, 0xff)
		if n < 0 {
			break
		}
		m := msg[:n]
		msg = msg[n+1:]
		if len(m) < 4 || m[0]&0xf0 != 0x80 || m[1] != 0x01 {
			continue // not a command
		}
		v.addr = m[0]
		drive := func(i int, on bool) { next[i] = on; starts = starts || on }
		switch {
		case m[2] == 0x06 && m[3] == 0x01 && len(m) >= 8:
			drive(0, m[6] != 3 || m[7] != 3)
		case m[2] == 0x06 && m[3] >= 0x02 && m[3] <= 0x05: // to a position, home, reset: ends by itself
			next[0] = false
		case m[2] == 0x04 && m[3] == 0x07 && len(m) >= 5:
			drive(1, m[4] != 0)
		case m[2] == 0x04 && m[3] == 0x47:
			next[1] = false
		case m[2] == 0x04 && m[3] == 0x08 && len(m) >= 5:
			drive(2, m[4] != 0)
		case m[2] == 0x04 && m[3] == 0x3f && len(m) >= 5 && m[4] == 0x02: // recall a preset
			next = [3]bool{}
		}
	}
	return next, starts
}

// toCamera takes a packet of the controller; old = it was under way for too long. nil = throw it away.
func (v *visca) toCamera(b []byte, old bool) []byte {
	msg, headed := viscaSplit(b)
	next, starts := v.look(msg)
	if old && starts {
		return nil
	}
	v.drives = next
	if !headed {
		return b
	}
	v.headed = true
	if binary.BigEndian.Uint16(b) == viscaReset {
		v.shift, v.own = 0, nil // the camera counts anew
	}
	v.seq = binary.BigEndian.Uint32(b[4:]) + v.shift
	if v.shift == 0 {
		return b
	}
	b = bytes.Clone(b)
	binary.BigEndian.PutUint32(b[4:], v.seq)
	return b
}

// fromCamera takes an answer; nil = it belongs to a command of our own.
func (v *visca) fromCamera(b []byte) []byte {
	if _, headed := viscaSplit(b); !headed || v.shift == 0 {
		return b
	}
	seq := binary.BigEndian.Uint32(b[4:])
	if v.own[seq] {
		return nil
	}
	b = bytes.Clone(b)
	binary.BigEndian.PutUint32(b[4:], seq-v.shift)
	return b
}

func (v *visca) moving() bool { return v.drives != [3]bool{} }

// stop makes the commands that hold the camera; one packet each.
func (v *visca) stop(drives [3]bool) [][]byte {
	var out [][]byte
	for i, m := range [3][]byte{
		{v.addr, 0x01, 0x06, 0x01, 0x01, 0x01, 0x03, 0x03, 0xff},
		{v.addr, 0x01, 0x04, 0x07, 0x00, 0xff},
		{v.addr, 0x01, 0x04, 0x08, 0x00, 0xff},
	} {
		if !drives[i] {
			continue
		}
		if v.headed {
			if v.own == nil || len(v.own) > 200 {
				v.own = map[uint32]bool{}
			}
			v.seq++
			v.shift++
			v.own[v.seq] = true
			h := make([]byte, viscaHead, viscaHead+len(m))
			binary.BigEndian.PutUint16(h, viscaCommand)
			binary.BigEndian.PutUint16(h[2:], uint16(len(m)))
			binary.BigEndian.PutUint32(h[4:], v.seq)
			m = append(h, m...)
		}
		out = append(out, m)
	}
	return out
}
