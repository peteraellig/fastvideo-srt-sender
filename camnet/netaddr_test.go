package camnet

import (
	"strings"
	"testing"
)

// Only reads and writes nothing: the real adding needs administrator rights.
func TestAdaptersAndScript(t *testing.T) {
	list := Adapters()
	for _, a := range list {
		t.Logf("%d %q %q %v dhcp=%v nets=%v", a.Index, a.Name, a.What, a.Addrs, a.dhcp, a.nets)
	}
	for _, s := range []string{"", "8.8.8.8", "127.0.0.5", "abc"} {
		if _, err := (Change{Adapter: 1, Add: []string{s}}).script("p"); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	for _, a := range list {
		if len(a.nets) == 0 {
			continue
		}
		text, err := Change{Adapter: a.Index, Add: []string{"10.213.77.9", "10.213.77.10"}, Rule: "test rule"}.script(`C:\x y\p.exe`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "localip=10.213.77.9,10.213.77.10 ") || strings.Count(text, "add address") != 2 || !strings.Contains(text, "address=10.213.77.9 mask=255.255.255.0 store=persistent skipassource=true") ||
			!strings.Contains(text, "localport=52381,1259") || a.dhcp != strings.Contains(text, "dhcpstaticip") {
			t.Fatal(text)
		}
		if _, err := (Change{Adapter: a.Index, Add: []string{"10.213.77.255"}}).script("p"); err == nil {
			t.Error("broadcast address accepted")
		}
		for _, n := range a.nets {
			if n.Addr().IsPrivate() {
				if !OnThisPC(n.Addr().String()) {
					t.Error("own address not found")
				}
				if _, err := (Change{Adapter: a.Index, Add: []string{n.Masked().Addr().String()}}).script("p"); err == nil {
					t.Error("network address accepted")
				}
			}
		}
		// Something this program did not add is never deleted without being named.
		text, _ = Change{Remove: []string{"10.213.77.8"}}.script("p")
		if text != "" {
			t.Fatal(text)
		}
	}
}
