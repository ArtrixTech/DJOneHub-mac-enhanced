//go:build darwin && cgo

package main

import (
	"os/exec"
	"testing"
)

func TestNetInfoNativeParityWithCLI(t *testing.T) {
	t.Run("default route", func(t *testing.T) {
		native, ok := discoverMacDefaultRouteNative()
		if !ok {
			t.Fatal("discoverMacDefaultRouteNative returned ok=false")
		}
		out, err := exec.Command("route", "-n", "get", "default").Output()
		if err != nil {
			t.Skipf("no CLI default route available: %v", err)
		}
		cli := parseMacDefaultRoute(string(out))
		if cli.Interface != "" && native.Interface != cli.Interface {
			t.Fatalf("native default route interface = %q, CLI = %q (native=%+v cli=%+v)", native.Interface, cli.Interface, native, cli)
		}
		if cli.Gateway != "" && native.Gateway != cli.Gateway {
			t.Fatalf("native default route gateway = %q, CLI = %q (native=%+v cli=%+v)", native.Gateway, cli.Gateway, native, cli)
		}
	})

	t.Run("network interfaces", func(t *testing.T) {
		native, ok := discoverMacNetworkInterfacesNative()
		if !ok {
			t.Fatal("discoverMacNetworkInterfacesNative returned ok=false")
		}
		out, err := exec.Command("ifconfig").Output()
		if err != nil {
			t.Fatalf("ifconfig failed: %v", err)
		}
		cli := parseIfconfigInterfaces(string(out))
		nativeByName := make(map[string]macNetInterface, len(native))
		for _, item := range native {
			nativeByName[item.Name] = item
		}
		for _, want := range cli {
			got, exists := nativeByName[want.Name]
			if !exists {
				t.Fatalf("native interfaces missing %q (cli=%+v)", want.Name, want)
			}
			if got.Kind != want.Kind || got.Status != want.Status || got.IPv4 != want.IPv4 || got.MAC != want.MAC {
				t.Fatalf("interface %q mismatch: native=%+v cli=%+v", want.Name, got, want)
			}
		}
	})

	t.Run("interface counters", func(t *testing.T) {
		native, ok := discoverMacInterfaceCountersNative()
		if !ok {
			t.Fatal("discoverMacInterfaceCountersNative returned ok=false")
		}
		out, err := exec.Command("netstat", "-ibn").Output()
		if err != nil {
			t.Fatalf("netstat -ibn failed: %v", err)
		}
		cli := parseMacInterfaceCounters(string(out))
		// parseMacInterfaceCounters assumes a MAC address column (11 fields),
		// which matches all Ethernet en* interfaces; MAC-less interfaces like
		// utun* only have 10 fields in netstat -ibn so compare Ethernet en*.
		checked := 0
		for name, want := range cli {
			got, exists := native[name]
			if !exists {
				t.Fatalf("native counters missing interface %q", name)
			}
			if len(name) < 3 || name[:2] != "en" {
				continue
			}
			checked++
			if want.RX > 0 && got.RX == 0 {
				t.Fatalf("interface %q native RX=0 while CLI RX=%d", name, want.RX)
			}
			if want.TX > 0 && got.TX == 0 {
				t.Fatalf("interface %q native TX=0 while CLI TX=%d", name, want.TX)
			}
			// Native call ran just before netstat, so CLI counters should be >= native
			// and close on active interfaces (e.g. en0).
			if got.RX > want.RX+64*1024*1024 || got.TX > want.TX+64*1024*1024 {
				t.Fatalf("interface %q native counters (%+v) unexpectedly far ahead of CLI (%+v)", name, got, want)
			}
		}
		if checked == 0 {
			t.Fatal("expected at least one en* interface in counter comparison")
		}
	})

	t.Run("hardware ports", func(t *testing.T) {
		native, ok := discoverMacHardwarePortsNative()
		if !ok {
			t.Fatal("discoverMacHardwarePortsNative returned ok=false")
		}
		out, err := exec.Command("/usr/sbin/networksetup", "-listallhardwareports").Output()
		if err != nil {
			t.Fatalf("networksetup -listallhardwareports failed: %v", err)
		}
		cli := parseMacHardwarePorts(string(out))
		nativeByDev := make(map[string]macHardwarePort, len(native))
		for _, p := range native {
			nativeByDev[p.Device] = p
		}
		for _, want := range cli {
			got, exists := nativeByDev[want.Device]
			if !exists {
				t.Fatalf("native hardware ports missing device %q (cli=%+v; native=%+v)", want.Device, want, native)
			}
			if got.Name != want.Name {
				t.Fatalf("hardware port %q name mismatch: native=%q cli=%q", want.Device, got.Name, want.Name)
			}
		}
	})

	t.Run("network services", func(t *testing.T) {
		native, ok := discoverMacNetworkServicesNative()
		if !ok {
			t.Fatal("discoverMacNetworkServicesNative returned ok=false")
		}
		out, err := exec.Command("/usr/sbin/networksetup", "-listnetworkserviceorder").CombinedOutput()
		if err != nil {
			t.Fatalf("networksetup -listnetworkserviceorder failed: %v", err)
		}
		cli := parseMacNetworkServices(string(out))
		if len(native) != len(cli) {
			t.Fatalf("network service count mismatch: native=%d cli=%d\nnative=%+v\ncli=%+v", len(native), len(cli), native, cli)
		}
		for i := range cli {
			if native[i] != cli[i] {
				t.Fatalf("network service[%d] mismatch:\nnative=%+v\ncli   =%+v", i, native[i], cli[i])
			}
		}
	})
}
