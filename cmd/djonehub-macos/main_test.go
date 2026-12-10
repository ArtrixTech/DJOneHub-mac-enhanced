package main

import (
	"errors"
	"sync"
	"testing"
	"time"

	"go.bug.st/serial/enumerator"
)

func TestPortScore(t *testing.T) {
	tests := []struct {
		name string
		port string
		want int
	}{
		{name: "named Quectel port", port: "/dev/cu.Quectel-AT", want: 100},
		{name: "usb modem", port: "/dev/cu.usbmodem2101", want: 80},
		{name: "usb serial", port: "/dev/cu.usbserial-1420", want: 60},
		{name: "windows COM", port: "COM12", want: 50},
		{name: "bluetooth", port: "/dev/cu.Bluetooth-Incoming-Port", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := portScore(tt.port); got != tt.want {
				t.Fatalf("portScore(%q) = %d, want %d", tt.port, got, tt.want)
			}
		})
	}
}

func TestFilterCandidateATPorts(t *testing.T) {
	windows := filterCandidateATPorts([]string{"COM3", "COM12", "LPT1", ""}, "windows")
	if len(windows) != 2 || windows[0] != "COM3" || windows[1] != "COM12" {
		t.Fatalf("Windows ports = %v, want [COM3 COM12]", windows)
	}

	// Fallback name-only filtering on macOS must never blindly probe generic
	// /dev/cu.usbmodem* or /dev/cu.wchusbserial* ports (e.g. ESP32 USB-JTAG
	// debug boards), which can wedge inside kernel close(fd).
	darwin := filterCandidateATPorts([]string{
		"/dev/cu.Bluetooth-Incoming-Port",
		"/dev/cu.usbmodem11101",
		"/dev/cu.wchusbserial1420",
		"/dev/tty.usbmodem11101",
		"/dev/tty.Quectel-AT",
		"/dev/cu.Quectel-AT",
		"/dev/cu.DJI-Modem",
	}, "darwin")
	if len(darwin) != 2 || darwin[0] != "/dev/cu.Quectel-AT" || darwin[1] != "/dev/cu.DJI-Modem" {
		t.Fatalf("Darwin fallback ports = %v, want [/dev/cu.Quectel-AT /dev/cu.DJI-Modem]", darwin)
	}
}

func TestFilterCandidateATPortDetailsRejectsNonModemUSB(t *testing.T) {
	details := []*enumerator.PortDetails{
		{Name: "/dev/cu.debug-console", IsUSB: false},
		{Name: "/dev/cu.Bluetooth-Incoming-Port", IsUSB: false},
		{Name: "/dev/cu.usbmodem11101", IsUSB: true, VID: "303A", PID: "1001"},    // Espressif ESP32 USB-Serial-JTAG
		{Name: "/dev/cu.wchusbserial1420", IsUSB: true, VID: "1A86", PID: "7523"}, // WCH CH340
		{Name: "/dev/cu.usbserial-1420", IsUSB: true, VID: "0403", PID: "6001"},   // FTDI
		{Name: "/dev/tty.usbmodem2101", IsUSB: true, VID: "2C7C", PID: "0125"},    // dial-in duplicate must be skipped
		{Name: "/dev/cu.usbmodem2101", IsUSB: true, VID: "2C7C", PID: "0125"},     // Quectel EG25-G
		{Name: "/dev/cu.usbmodem2102", IsUSB: true, VID: "2c7c", PID: "0800"},     // Other Quectel modem
		{Name: "/dev/cu.usbmodem3001", IsUSB: true, VID: "2CA3", PID: "4006"},     // DJI / Baiwang
		{Name: "/dev/cu.usbmodem3002", IsUSB: true, VID: "2CA3", PID: "9999"},     // Non-modem DJI USB device
		{Name: "/dev/cu.Quectel-AT", IsUSB: false},
	}

	got := filterCandidateATPortDetails(details, "darwin")
	want := []string{
		"/dev/cu.usbmodem2101",
		"/dev/cu.usbmodem2102",
		"/dev/cu.usbmodem3001",
		"/dev/cu.Quectel-AT",
	}
	if len(got) != len(want) {
		t.Fatalf("darwin detailed ports = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("darwin detailed ports[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	winDetails := []*enumerator.PortDetails{
		{Name: "COM3", IsUSB: true, VID: "303A", PID: "1001"},
		{Name: "COM5", IsUSB: true, VID: "2C7C", PID: "0125"},
		{Name: "COM6", IsUSB: true, VID: "2CA3", PID: "4006"},
		{Name: "COM1", IsUSB: false},
		{Name: "COM8", IsUSB: false, Product: "Quectel USB AT Port"},
	}
	gotWin := filterCandidateATPortDetails(winDetails, "windows")
	wantWin := []string{"COM5", "COM6", "COM8"}
	if len(gotWin) != len(wantWin) {
		t.Fatalf("windows detailed ports = %v, want %v", gotWin, wantWin)
	}
	for i := range wantWin {
		if gotWin[i] != wantWin[i] {
			t.Fatalf("windows detailed ports[%d] = %q, want %q (all=%v)", i, gotWin[i], wantWin[i], gotWin)
		}
	}
}

func TestDiscoverATPortBoundedDoesNotHangOnWedgedProbe(t *testing.T) {
	releaseHung := make(chan struct{})
	defer close(releaseHung)

	var mu sync.Mutex
	probed := make([]string, 0, 2)
	start := time.Now()
	port, err := discoverATPortWith(
		[]string{"/dev/cu.usbmodem2101", "/dev/cu.usbmodem2102"},
		"darwin",
		50*time.Millisecond,
		100*time.Millisecond,
		400*time.Millisecond,
		func(p string, _ time.Duration) (string, error) {
			mu.Lock()
			probed = append(probed, p)
			mu.Unlock()
			if p == "/dev/cu.usbmodem2101" {
				<-releaseHung
				return "", errors.New("wedged")
			}
			return "860000000000001", nil
		},
	)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("discoverATPortWith returned error: %v", err)
	}
	if port != "/dev/cu.usbmodem2102" {
		t.Fatalf("port = %q, want /dev/cu.usbmodem2102", port)
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("discoverATPortWith took %v; expected bounded return after wedged probe", elapsed)
	}
	mu.Lock()
	gotProbed := append([]string(nil), probed...)
	mu.Unlock()
	if len(gotProbed) != 2 || gotProbed[0] != "/dev/cu.usbmodem2101" || gotProbed[1] != "/dev/cu.usbmodem2102" {
		t.Fatalf("probed = %v, want [/dev/cu.usbmodem2101 /dev/cu.usbmodem2102]", gotProbed)
	}
}

func TestParseUSBNetMode(t *testing.T) {
	for _, tt := range []struct {
		response string
		want     string
	}{
		{response: "AT+QCFG=\"usbnet\"\r\n+QCFG: \"usbnet\",0\r\nOK", want: "0"},
		{response: "+QCFG: \"usbnet\",1\r\nOK", want: "1"},
		{response: "ERROR", want: ""},
	} {
		if got := parseUSBNetMode(tt.response); got != tt.want {
			t.Fatalf("parseUSBNetMode(%q) = %q, want %q", tt.response, got, tt.want)
		}
	}
}

func TestParseUSBConfigPreservesEveryNonUACField(t *testing.T) {
	config, err := parseUSBConfig(`AT+QCFG="usbcfg"
+QCFG: "usbcfg",0x2C7C,0x0125,1,1,1,1,1,0,1
OK`)
	if err != nil {
		t.Fatal(err)
	}
	if !config.uacEnabled() {
		t.Fatal("expected UAC enabled")
	}
	want := `AT+QCFG="usbcfg",0x2C7C,0x0125,1,1,1,1,1,0,0`
	if got := config.withUAC(false); got != want {
		t.Fatalf("mobile command = %q, want %q", got, want)
	}
}

func TestParseUSBConfigRejectsUnknownLayout(t *testing.T) {
	for _, response := range []string{
		`+QCFG: "usbcfg",0x2C7C,0x0125,1,1,1`,
		`+QCFG: "usbcfg",0x2C7C,0x0125,1,1,1,1,1,0,2`,
		`ERROR`,
	} {
		if _, err := parseUSBConfig(response); err == nil {
			t.Fatalf("parseUSBConfig(%q) unexpectedly succeeded", response)
		}
	}
}

func TestParseMacNetworkServices(t *testing.T) {
	input := `An asterisk (*) denotes that a network service is disabled.
(1) Wi-Fi
(Hardware Port: Wi-Fi, Device: en0)

(2) Baiwang 2
(Hardware Port: Baiwang, Device: en8)

(*) Baiwang
(Hardware Port: Baiwang, Device: en10)
`
	services := parseMacNetworkServices(input)
	if len(services) != 3 {
		t.Fatalf("service count = %d, want 3", len(services))
	}
	if services[1].Name != "Baiwang 2" || services[1].Device != "en8" ||
		services[1].Disabled || !isDJICellularService(services[1]) {
		t.Fatalf("active cellular service = %+v", services[1])
	}
	if !services[2].Disabled || !isDJICellularService(services[2]) {
		t.Fatalf("disabled cellular service = %+v", services[2])
	}
}

func TestIsDJICellularServiceRelaxed(t *testing.T) {
	tests := []struct {
		name    string
		service macNetworkService
		want    bool
	}{
		{
			name:    "hardware port Baiwang",
			service: macNetworkService{Name: "Baiwang 2", HardwarePort: "Baiwang", Device: "en8"},
			want:    true,
		},
		{
			name:    "service name contains baiwang",
			service: macNetworkService{Name: "Baiwang", HardwarePort: "USB LAN", Device: "en6"},
			want:    true,
		},
		{
			name:    "mixed case",
			service: macNetworkService{Name: "BAIWANG", HardwarePort: "baiwang", Device: "en10"},
			want:    true,
		},
		{
			name:    "not a cellular service",
			service: macNetworkService{Name: "Wi-Fi", HardwarePort: "Wi-Fi", Device: "en0"},
			want:    false,
		},
		{
			name:    "baiwang without en device",
			service: macNetworkService{Name: "Baiwang", HardwarePort: "Baiwang", Device: "bridge0"},
			want:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDJICellularService(tt.service); got != tt.want {
				t.Fatalf("isDJICellularService(%+v) = %v, want %v", tt.service, got, tt.want)
			}
		})
	}
}

func TestIsLocallyAdministeredMAC(t *testing.T) {
	tests := []struct {
		mac  string
		want bool
	}{
		{mac: "3e:cc:eb:30:27:93", want: true},
		{mac: "02:00:00:00:00:01", want: true},
		{mac: "3e-cc-eb-30-27-93", want: true},
		{mac: "00:1a:2b:3c:4d:5e", want: false},
		{mac: "ac:de:48:00:11:22", want: false},
		{mac: "", want: false},
		{mac: "not-a-mac", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.mac, func(t *testing.T) {
			if got := isLocallyAdministeredMAC(tt.mac); got != tt.want {
				t.Fatalf("isLocallyAdministeredMAC(%q) = %v, want %v", tt.mac, got, tt.want)
			}
		})
	}
}

func TestSelectUnprovisionedUSBInterface(t *testing.T) {
	interfaces := []macNetInterface{
		{Name: "en0", Kind: "ethernet", MAC: "ac:de:48:00:11:22"},
		{Name: "en8", Kind: "ethernet", MAC: "3e:cc:eb:30:27:93"},
		{Name: "en10", Kind: "ethernet", MAC: "02:00:00:00:00:01"},
		{Name: "awdl0", Kind: "apple-wireless", MAC: "3e:00:00:00:00:01"},
	}
	services := []macNetworkService{
		{Name: "Baiwang 2", HardwarePort: "Baiwang", Device: "en8"},
	}
	if got := selectUnprovisionedUSBInterface(interfaces, services); got != "en10" {
		t.Fatalf("selectUnprovisionedUSBInterface = %q, want en10 (en8 has a service, en0 built-in)", got)
	}
	if got := selectUnprovisionedUSBInterface(nil, services); got != "" {
		t.Fatalf("selectUnprovisionedUSBInterface(nil) = %q, want empty", got)
	}
}

func TestParseMacIPv4ServiceInfo(t *testing.T) {
	info := parseMacIPv4ServiceInfo(`DHCP Configuration
IP address: 192.168.225.29
Subnet mask: 255.255.255.0
Router: 192.168.225.1
`)
	if info.Address != "192.168.225.29" || info.Subnet != "255.255.255.0" {
		t.Fatalf("IPv4 service info = %+v", info)
	}
}

func TestInitUSBATESIMManagerAfterDelayedUSBOpen(t *testing.T) {
	instance := &app{}

	manager, switchAllowed := instance.currentESIMManager()
	if manager != nil || switchAllowed {
		t.Fatalf("initial eSIM state = (%v, %v), want unavailable", manager, switchAllowed)
	}

	instance.initUSBATESIMManager()
	manager, switchAllowed = instance.currentESIMManager()
	if manager == nil {
		t.Fatal("USB AT recovery did not initialize the eSIM manager")
	}
	if !switchAllowed {
		t.Fatal("USB AT eSIM manager should allow profile switching")
	}

	instance.initUSBATESIMManager()
	managerAgain, _ := instance.currentESIMManager()
	if managerAgain != manager {
		t.Fatal("repeated USB AT recovery replaced the existing eSIM manager")
	}
}
