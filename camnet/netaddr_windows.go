package camnet

// Addresses of this PC. The receiver takes an address of its own for each camera, and the sender may need one in the
// network of the camera when that hangs on an adapter of its own. Adding one needs administrator rights: a small
// script next to the settings does it, Windows asks before. The address is an additional one, everything the adapter
// had stays, also one that comes from the router (DHCP).

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Adapter is a network adapter with a cable or a WLAN connection.
type Adapter struct {
	Index int      `json:"index"`
	Name  string   `json:"name"` // as in Windows, for example "Ethernet 3"
	What  string   `json:"what"` // the hardware
	Addrs []string `json:"addrs"`
	dhcp  bool
	nets  []netip.Prefix
	twice []netip.Addr // Windows found another device with this address
	ready []netip.Addr
}

func Adapters() []Adapter {
	size := uint32(20000)
	var buf []byte
	for {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_DNS_SERVER,
			0, (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW {
			return nil
		}
	}
	list := []Adapter{}
	for a := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); a != nil; a = a.Next {
		if a.OperStatus != windows.IfOperStatusUp || a.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		k := Adapter{Index: int(a.IfIndex), Name: windows.UTF16PtrToString(a.FriendlyName), What: windows.UTF16PtrToString(a.Description),
			Addrs: []string{}, dhcp: a.Flags&0x4 != 0} // IP_ADAPTER_DHCP_ENABLED
		for u := a.FirstUnicastAddress; u != nil; u = u.Next {
			ip, ok := netip.AddrFromSlice(u.Address.IP())
			if ip = ip.Unmap(); !ok || !ip.Is4() {
				continue
			}
			switch u.DadState {
			case 2: // IpDadStateDuplicate
				k.twice = append(k.twice, ip)
				continue
			case 4: // IpDadStatePreferred
				k.ready = append(k.ready, ip)
			}
			k.nets = append(k.nets, netip.PrefixFrom(ip, int(u.OnLinkPrefixLength)))
			if !ip.IsLinkLocalUnicast() {
				k.Addrs = append(k.Addrs, ip.String())
			}
		}
		list = append(list, k)
	}
	return list
}

// Way finds the adapter through which this address is reached directly; "" = none, only over the router.
func Way(addr string) (adapter, own string) {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return "", ""
	}
	for _, a := range Adapters() {
		for _, n := range a.nets {
			if n.Contains(ip) {
				return a.Name, n.Addr().String()
			}
		}
	}
	return "", ""
}

// Change is what the script shall do; empty fields are left out.
type Change struct {
	Adapter int      // index
	Add     []string // addresses; one that the adapter has already is left as it is
	Source  bool     // this PC itself may use them for its own connections
	Remove  []string // addresses this program has added earlier
	Rule    string   // name of the firewall rule for Add; an older one of this name goes
	Script  string   // path of the script
}

func place(adapter int, addr string) (a Adapter, bits int, err error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return a, 0, errors.New("enter a private IPv4 address, for example 192.168.1.241")
	}
	for _, k := range Adapters() {
		if k.Index == adapter {
			a = k
		} else {
			for _, n := range k.nets {
				if n.Contains(ip) {
					return a, 0, fmt.Errorf("this address belongs to the network of the adapter %q", k.Name)
				}
			}
		}
	}
	if a.Index == 0 {
		return a, 0, errors.New("this network adapter is not connected")
	}
	bits = 24 // also for a second network on the same adapter
	fits := false
	for _, n := range a.nets {
		if n.Addr().IsLinkLocalUnicast() {
			continue
		}
		if n.Contains(ip) {
			fits, bits = true, n.Bits()
		}
	}
	host := binary.BigEndian.Uint32(ip.AsSlice()) & (1<<(32-bits) - 1)
	if bits < 31 && (host == 0 || host == 1<<(32-bits)-1) {
		return a, 0, errors.New("this address stands for the whole network, take another one")
	}
	if fits && !a.own(ip) && answersARP(ip) {
		return a, 0, errTwice
	}
	return a, bits, nil
}

func (a *Adapter) own(ip netip.Addr) bool {
	for _, n := range a.nets {
		if n.Addr() == ip {
			return true
		}
	}
	return false
}

var sendARP = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("SendARP")

func answersARP(ip netip.Addr) bool {
	var mac [8]byte
	n := uint32(len(mac))
	b := ip.As4()
	r, _, _ := sendARP.Call(uintptr(binary.LittleEndian.Uint32(b[:])), 0, uintptr(unsafe.Pointer(&mac[0])), uintptr(unsafe.Pointer(&n)))
	return r == 0 && n > 0
}

// has: the adapter that has the address now.
func has(addr string) (Adapter, bool) {
	ip, err := netip.ParseAddr(addr)
	if err == nil {
		for _, a := range Adapters() {
			if a.own(ip) {
				return a, true
			}
		}
	}
	return Adapter{}, false
}

// OnThisPC tells whether an adapter has this address.
func OnThisPC(addr string) bool { _, ok := has(addr); return ok }

func (c Change) script(exe string) (string, error) {
	var l, adds []string
	for _, r := range c.Remove {
		if a, ok := has(r); ok {
			l = append(l, fmt.Sprintf("netsh interface ipv4 delete address name=%d address=%s", a.Index, r))
		}
	}
	if c.Rule != "" {
		l = append(l, fmt.Sprintf("netsh advfirewall firewall delete rule name=\"%s\" >nul 2>nul", c.Rule))
	}
	// The check asks the network whether an address is free, which takes up to three seconds: all at the same time.
	errs := make([]error, len(c.Add))
	lines := make([]string, len(c.Add))
	dhcp := make([]bool, len(c.Add))
	var wg sync.WaitGroup
	for i, addr := range c.Add {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, bits, err := place(c.Adapter, addr)
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", addr, err)
				return
			}
			if ip, _ := netip.ParseAddr(addr); !a.own(ip) {
				dhcp[i] = a.dhcp
				lines[i] = fmt.Sprintf("netsh interface ipv4 add address name=%d address=%s mask=%s store=persistent skipassource=%t || exit /b 12",
					a.Index, addr, net.IP(net.CIDRMask(bits, 32)), !c.Source)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return "", errors.New(strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	for _, s := range lines {
		if s != "" {
			adds = append(adds, s)
		}
	}
	if c.Rule != "" && len(c.Add) > 0 {
		for _, proto := range []string{"tcp", "udp"} {
			var ports []string
			for _, p := range Ports {
				if p.Net == proto {
					ports = append(ports, fmt.Sprint(p.Port))
				}
			}
			l = append(l, fmt.Sprintf("netsh advfirewall firewall add rule name=\"%s\" dir=in action=allow protocol=%s localip=%s localport=%s remoteip=localsubnet program=\"%s\" enable=yes profile=any",
				c.Rule, proto, strings.Join(c.Add, ","), strings.Join(ports, ","), exe))
		}
	}
	if slices.Contains(dhcp, true) { // otherwise Windows gives up the address from the router
		l = append(l, fmt.Sprintf("netsh interface ipv4 set interface interface=%d dhcpstaticipcoexistence=enabled store=persistent || exit /b 11", c.Adapter))
	}
	if l = append(l, adds...); len(l) == 0 {
		return "", nil
	}
	return "@echo off\r\nrem Written by the program for the network of the cameras. Needs administrator rights.\r\nchcp 65001 >nul\r\n" +
		strings.Join(l, "\r\n") + "\r\nexit /b 0\r\n", nil
}

// Run does it; it returns when the address is ready, or with what went wrong.
func (c Change) Run() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	text, err := c.script(exe)
	if err != nil || text == "" {
		return err
	}
	if err := os.WriteFile(c.Script, []byte(text), 0o644); err != nil {
		return err
	}
	ps := fmt.Sprintf("try { $p = Start-Process -FilePath $env:ComSpec -ArgumentList '/c \"\"%s\"\"' -Verb RunAs -WindowStyle Hidden -Wait -PassThru; exit $p.ExitCode } catch { exit 1223 }",
		strings.ReplaceAll(c.Script, "'", "''"))
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == 1223 {
			return errors.New("Windows did not allow it (administrator rights refused)")
		}
		return fmt.Errorf("Windows did not take the address (error %d)", exit.ExitCode())
	}
	if err != nil {
		return err
	}
	missing := c.Add
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		var ready, twice []netip.Addr
		for _, a := range Adapters() {
			ready, twice = append(ready, a.ready...), append(twice, a.twice...)
		}
		missing = nil
		for _, addr := range c.Add {
			ip, _ := netip.ParseAddr(addr)
			if slices.Contains(twice, ip) {
				return fmt.Errorf("%s: %w", addr, errTwice)
			}
			if !slices.Contains(ready, ip) {
				missing = append(missing, addr)
			}
		}
		if len(missing) == 0 {
			return nil
		}
	}
	return fmt.Errorf("added, but Windows has not made it ready: %s", strings.Join(missing, ", "))
}

var errTwice = errors.New("another device has this address already, take a free one")
