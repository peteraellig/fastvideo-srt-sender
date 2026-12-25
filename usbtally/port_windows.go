package usbtally

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The USB serial port every ESP32-S3 (and C3, C6 ...) has built in. It does not tell which board it is.
const (
	usbDevice = `USB\VID_303A&PID_1001\`
	usbPort   = `USB\VID_303A&PID_1001&MI_00\`
)

// List names the ESP32 devices plugged in, without opening them.
func List() ([]Found, error) {
	set, err := windows.SetupDiGetClassDevsEx(nil, "USB", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()
	chips := map[string]string{} // what the instance of the port begins with -> number of the chip
	var ports []string
	for i := 0; ; i++ {
		info, err := set.EnumDeviceInfo(i)
		if err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
				break
			}
			continue
		}
		id, err := set.DeviceInstanceID(info)
		if err != nil {
			continue
		}
		up := strings.ToUpper(id)
		if serial, ok := strings.CutPrefix(up, usbDevice); ok {
			if prefix := registryText(id, "ParentIdPrefix"); prefix != "" {
				chips[strings.ToUpper(prefix)] = strings.ReplaceAll(serial, ":", "")
			}
		} else if strings.HasPrefix(up, usbPort) {
			ports = append(ports, id)
		}
	}
	var out []Found
	for _, id := range ports {
		instance := strings.ToUpper(id[len(usbPort):])
		name := registryText(id+`\Device Parameters`, "PortName")
		for prefix, chip := range chips {
			if name != "" && len(chip) == 12 && strings.HasPrefix(instance, prefix+"&") {
				out = append(out, Found{Port: name, Chip: chip})
			}
		}
	}
	return out, nil
}

func registryText(instance, name string) string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\`+instance, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	s, _, _ := k.GetStringValue(name)
	return s
}

type comPort struct{ h windows.Handle }

// Open opens the port with both control lines off. They must stay off: set and released one after the other they
// restart the chip or leave it waiting for a new program (seen at the devices).
func Open(name string) (Port, error) {
	path, err := windows.UTF16PtrFromString(`\\.\` + name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil, ErrBusy
		}
		return nil, err
	}
	const maxDWORD = 0xFFFFFFFF
	dcb := windows.DCB{BaudRate: 115200, ByteSize: 8, Flags: 1} // binary, DTR and RTS off, no flow control
	dcb.DCBlength = 28                                          // sizeof(DCB)
	// Read gives what is there at once and else waits up to 20 ms for the first byte.
	times := windows.CommTimeouts{ReadIntervalTimeout: maxDWORD, ReadTotalTimeoutMultiplier: maxDWORD, ReadTotalTimeoutConstant: 20, WriteTotalTimeoutConstant: 1000}
	if err = windows.SetCommState(h, &dcb); err == nil {
		err = windows.SetCommTimeouts(h, &times)
	}
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &comPort{h}, nil
}

func (p *comPort) Read(b []byte) (int, error) {
	var n uint32
	err := windows.ReadFile(p.h, b, &n, nil)
	return int(n), err
}

func (p *comPort) Write(b []byte) (int, error) {
	var n uint32
	err := windows.WriteFile(p.h, b, &n, nil)
	// The program on the device does not read its port, like the one from the factory on the ESP32-S3-Matrix.
	if errors.Is(err, windows.ERROR_SEM_TIMEOUT) || err == nil && int(n) < len(b) {
		err = ErrSilent
	}
	return int(n), err
}

// Lines sets DTR and then RTS: Windows hands DTR on only together with RTS.
func (p *comPort) Lines(dtr, rts bool) error {
	d, r := uint32(windows.CLRDTR), uint32(windows.CLRRTS)
	if dtr {
		d = windows.SETDTR
	}
	if rts {
		r = windows.SETRTS
	}
	if err := windows.EscapeCommFunction(p.h, d); err != nil {
		return err
	}
	return windows.EscapeCommFunction(p.h, r)
}

func (p *comPort) Close() error { return windows.CloseHandle(p.h) }
