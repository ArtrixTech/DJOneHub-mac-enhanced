package main

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/damonto/euicc-go/driver"
	"github.com/iniwex5/vohive/internal/backend"
	"github.com/iniwex5/vohive/internal/config"
	"github.com/iniwex5/vohive/internal/esim"
	"github.com/iniwex5/vohive/internal/modem"
	"github.com/iniwex5/vohive/pkg/smscodec"
	"go.bug.st/serial"
	"go.bug.st/serial/enumerator"
)

//go:embed web/*
var webAssets embed.FS

const appVersion = "1.2.10"

type receivedSMS struct {
	Sender    string    `json:"sender"`
	Content   string    `json:"content"`
	Code      string    `json:"code,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

type profileNote struct {
	Label string `json:"label"`
	Phone string `json:"phone"`
	Tags  string `json:"tags"`
}

type phonebookProbeResult struct {
	StorageSupported bool              `json:"storage_supported"`
	StorageSelected  bool              `json:"storage_selected"`
	ReadSupported    bool              `json:"read_supported"`
	WriteSupported   bool              `json:"write_supported"`
	StorageStatus    string            `json:"storage_status"`
	Responses        map[string]string `json:"responses"`
}

type moduleProfileNote struct {
	Index int    `json:"index"`
	ICCID string `json:"iccid"`
	Label string `json:"label"`
	Phone string `json:"phone"`
	Tags  string `json:"tags"`
}

type modulePhonebookEntry struct {
	Index  int
	Number string
	Text   string
}

type app struct {
	modem             *modem.Manager
	esimMu            sync.RWMutex
	esim              *esim.Manager
	esimSwitchAllowed bool
	usbATMu                  sync.RWMutex
	usbAT                    *usbAT
	usbATOpenedAt            time.Time
	usbATOpenInFlight        bool
	usbATConsecutiveTimeouts int
	usbStaticStatus          usbStaticStatus
	usbStaticValid           bool
	port              string
	demo              bool
	webConsole        bool
	discoveryError    string
	usbDevice         *usbDeviceStatus
	usbATBackoffUntil time.Time
	usbATBackoffErr   string

	smsMu          sync.RWMutex
	smsOperationMu sync.Mutex
	sms            []receivedSMS
	smsCacheLoaded bool
	smsStorePath   string
	smsSendMu      sync.Mutex
	smsReassembler *smscodec.Reassembler

	smsPollInterval  time.Duration
	smsAutoCleanupME bool
	smsLastPoll      time.Time
	smsLastPollError string

	callMu             sync.RWMutex
	activeCall         *callRecord
	callHistory        []callRecord
	callPollInterval   time.Duration
	callLastPoll       time.Time
	callLastPollError  string
	callConfigured     bool
	lastAnswerAt       time.Time
	callNotifier       func(callRecord)
	audio              *audioRouter
	audioManualSet     bool
	audioManualOn      bool
	lastAudioHealthLog time.Time
	// The native notifier registers this before a call.  When present, the
	// backend owns only module control and call state; MaVo's Swift service owns
	// every host-audio callback and media loop.
	swiftAudioHost bool

	moduleVoiceMu     sync.Mutex
	moduleVoiceOpMu   sync.Mutex
	moduleVoiceReady  bool
	moduleVoiceLast   time.Time
	moduleVoiceErr    string
	moduleVoiceDetail string

	moduleSetupMu sync.RWMutex
	moduleSetup   moduleSetupStatus

	gpsMu          sync.RWMutex
	gpsEnabled     bool
	gpsLastFix     *gpsFix
	gpsLastChecked time.Time
	gpsLastError   string

	profileNotesMu     sync.Mutex
	profileNotes       map[string]profileNote
	profileNotesLoaded bool
	profileNotesPath   string

	moduleNotesMu sync.Mutex

	trafficMu        sync.Mutex
	trafficBaselines map[string]networkByteCounters

	networkPolicyMu     sync.Mutex
	networkPolicyLoaded bool
	force4GOff          bool
	disabled4GServices  []string
	networkPolicyPath   string

	networkRepairMu        sync.Mutex
	usbProfileMu           sync.Mutex
	usbProfileIntentLoaded bool
	usbProfileMobileArmed  bool
	usbProfileIntentPath   string

	usbATOpenMu           sync.Mutex
	recoveryMu            sync.Mutex
	lostSignalCount       int
	signalRecoveryReboots int
	lastRadioCycle        time.Time
	lastModemReboot       time.Time
	lastNetworkCheck      time.Time
	// dhcpFailRounds counts consecutive ensureCellularDHCP rounds in which the
	// modem had a cellular IPv4 bearer but macOS still got no DHCP lease.
	dhcpFailRounds atomic.Int32
	// ifaceMissingSince is when the cellular service's en* device was first
	// seen absent (zero while present). ifaceMissingUnlockedSince is the same
	// but only counts time with the screen unlocked; ifaceMissingReboots counts
	// reboots spent on the current episode.
	ifaceMissingSince         time.Time
	ifaceMissingUnlockedSince time.Time
	ifaceMissingReboots       int
	lastIfaceMissingReboot    time.Time

	lockStateMu          sync.Mutex
	lockStateInitialized bool
	lastConsoleLocked    bool
	lastConsoleKnown     bool
	consoleUnlockedSince time.Time

	edgeLogOnce sync.Once
	edgeLog     *edgeLogger

	// proxyGuard repairs proxy cores whose TUN stays on a dead interface.
	proxyGuard *proxyGuard
}

type usbInterfaceStatus struct {
	Number    int `json:"number"`
	Class     int `json:"class"`
	Subclass  int `json:"subclass"`
	Protocol  int `json:"protocol"`
	Endpoints int `json:"endpoints"`
}

type usbDeviceStatus struct {
	Product    string               `json:"product"`
	Vendor     string               `json:"vendor"`
	VendorID   string               `json:"vendor_id"`
	ProductID  string               `json:"product_id"`
	LocationID string               `json:"location_id"`
	Speed      string               `json:"speed"`
	Mode       string               `json:"mode"`
	Interfaces []usbInterfaceStatus `json:"interfaces"`
}

type networkDiagnostic struct {
	USBNetMode        string            `json:"usbnet_mode"`
	USBCfg            string            `json:"usbcfg"`
	PDPContexts       []pdpContext      `json:"pdp_contexts"`
	ActiveContexts    []int             `json:"active_contexts"`
	PDPAddresses      []string          `json:"pdp_addresses"`
	MacInterfaces     []macNetInterface `json:"mac_interfaces"`
	DefaultRoute      macDefaultRoute   `json:"default_route"`
	USBNetworkPresent bool              `json:"usb_network_present"`
	USBDevice         *usbDeviceStatus  `json:"usb_device,omitempty"`
	Raw               map[string]string `json:"raw,omitempty"`
	Errors            map[string]string `json:"errors,omitempty"`
}

type pdpContext struct {
	ID  int    `json:"id"`
	PDN string `json:"pdn"`
	APN string `json:"apn"`
}

type usbProfileStatus struct {
	Mode           string `json:"mode"`
	UACEnabled     bool   `json:"uac_enabled"`
	Configuration  string `json:"configuration"`
	NeedsReconnect bool   `json:"needs_reconnect"`
	Message        string `json:"message,omitempty"`
}

type usbConfig struct{ fields []string }

func (c usbConfig) uacEnabled() bool { return len(c.fields) == 9 && c.fields[8] == "1" }

func (c usbConfig) withUAC(enabled bool) string {
	fields := append([]string(nil), c.fields...)
	if enabled {
		fields[8] = "1"
	} else {
		fields[8] = "0"
	}
	return `AT+QCFG="usbcfg",` + strings.Join(fields, ",")
}

func parseUSBConfig(resp string) (usbConfig, error) {
	re := regexp.MustCompile(`(?im)^\s*\+QCFG:\s*"usbcfg"\s*,\s*([^\r\n]+)`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return usbConfig{}, errors.New("模块未返回可识别的 USBCFG 配置")
	}
	fields := strings.Split(match[1], ",")
	if len(fields) != 9 {
		return usbConfig{}, fmt.Errorf("USBCFG 功能位数量异常（%d），已拒绝写入", len(fields))
	}
	for i := range fields {
		fields[i] = strings.TrimSpace(fields[i])
		if fields[i] == "" {
			return usbConfig{}, errors.New("USBCFG 含空字段，已拒绝写入")
		}
	}
	if fields[8] != "0" && fields[8] != "1" {
		return usbConfig{}, fmt.Errorf("USBCFG UAC 位异常（%s），已拒绝写入", fields[8])
	}
	return usbConfig{fields: fields}, nil
}

type macNetInterface struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	IPv4   string `json:"ipv4"`
	MAC    string `json:"mac,omitempty"`
	Kind   string `json:"kind"`
}

type macDefaultRoute struct {
	Interface string `json:"interface"`
	Gateway   string `json:"gateway"`
}

type networkByteCounters struct {
	RX uint64
	TX uint64
}

type networkTrafficSnapshot struct {
	Available    bool   `json:"available"`
	Interface    string `json:"interface,omitempty"`
	RXBytes      uint64 `json:"rx_bytes"`
	TXBytes      uint64 `json:"tx_bytes"`
	SessionRX    uint64 `json:"session_rx_bytes"`
	SessionTX    uint64 `json:"session_tx_bytes"`
	SessionTotal uint64 `json:"session_total_bytes"`
	SampledAtMS  int64  `json:"sampled_at_ms"`
	Error        string `json:"error,omitempty"`
}

type networkCheckResult struct {
	OK      bool   `json:"ok"`
	Summary string `json:"summary"`
	Detail  string `json:"detail"`
}

type cellularPolicyStatus struct {
	ForceOff bool     `json:"force_off"`
	Services []string `json:"services"`
}

func main() {
	platformCleanup := initPlatformRuntime()
	defer platformCleanup()

	var port string
	var listen string
	var demo bool
	var webConsole bool
	flag.StringVar(&port, "port", "", "AT serial port; auto-detected when omitted")
	flag.StringVar(&listen, "listen", "127.0.0.1:7575", "HTTP listen address")
	flag.BoolVar(&demo, "demo", false, "run the web UI with simulated modem data")
	flag.BoolVar(&webConsole, "web-console", false, "serve the embedded compatibility console")
	flag.Parse()

	logCleanup := initBackendLogging(demo)
	defer logCleanup()

	if demo {
		instance := newDemoApp()
		instance.webConsole = webConsole
		log.Printf("DJOneHub demo mode")
		serve(instance, listen)
		return
	}

	rootCtx, rootStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer rootStop()

	if strings.TrimSpace(port) == "" {
		var err error
		port, err = discoverATPort()
		if err != nil {
			usbDevice := discoverDJIUSBDevice()
			usbATDevice, usbATErr := openDJIUSBAT()
			instance := &app{
				port:             "未发现 AT 串口",
				discoveryError:   err.Error(),
				usbDevice:        usbDevice,
				usbAT:            usbATDevice,
				smsPollInterval:  8 * time.Second,
				smsAutoCleanupME: true,
				smsReassembler:   smscodec.NewReassembler(),
				callPollInterval: 3 * time.Second,
				audio:            newAudioRouter(),
				webConsole:       webConsole,
			}
			instance.loadSMSCache()
			instance.updateConsoleLockState(time.Now())
			if usbDevice != nil {
				log.Printf("DJI USB device detected without AT serial port: %s %s (%s:%s)",
					usbDevice.Vendor, usbDevice.Product, usbDevice.VendorID, usbDevice.ProductID)
			}
			if usbATErr != nil {
				log.Printf("USB AT unavailable: %v", usbATErr)
			} else {
				instance.usbATOpenedAt = time.Now()
				instance.port = usbATDevice.Description()
				instance.discoveryError = ""
				defer func() {
					if dev := instance.getUSBAT(); dev != nil {
						dev.Close()
					}
				}()
				log.Printf("USB AT bridge opened on DJI %s", usbATDevice.Description())
				if changed, profileErr := instance.autoEnableMacAudioProfile(); profileErr != nil {
					log.Printf("Mac audio profile check: %v", profileErr)
				} else if changed {
					instance.discoveryError = "正在恢复 Mac 完整模式，请等待模块重新连接"
				}
				if instance.getUSBAT() != nil {
					instance.initUSBATESIMManager()
					// Network repair can wait through two DHCP attempts. Do not
					// hold the local API listener hostage during startup: the App
					// must be able to show module/setup progress while 4G settles.
					go instance.ensureCellularDHCP()
				}
			}
			log.Printf("modem discovery skipped: %v", err)
			go instance.startSMSPoller(rootCtx)
			go instance.startCallPoller(rootCtx)
			go instance.startGPSPoller(rootCtx)
			go instance.startSignalRecovery(rootCtx)
			go instance.syncGPSState()
			serveWithContext(rootCtx, instance, listen)
			return
		}
	}

	cfg := config.DeviceConfig{
		ID:            "mac-modem",
		Name:          "DJI 4G Module",
		ATPort:        port,
		ManagePort:    port,
		DeviceBackend: backend.BackendAT,
		ESIMTransport: "at",
		BaudRate:      115200,
		DataBits:      8,
		StopBits:      1,
		Parity:        "none",
		SMSEnabled:    true,
	}
	manager, err := modem.New(cfg)
	if err != nil {
		log.Fatalf("create modem manager: %v", err)
	}

	instance := &app{
		modem: manager, port: port,
		smsPollInterval: 8 * time.Second, smsAutoCleanupME: true,
		callPollInterval: 3 * time.Second,
		audio:            newAudioRouter(),
		webConsole:       webConsole,
	}
	manager.SetSMSCallback(instance.recordSMS)
	if err := manager.Start(); err != nil {
		log.Fatalf("open modem on %s: %v", port, err)
	}
	defer manager.Stop()

	if !manager.WaitReady(15 * time.Second) {
		log.Printf("modem initialization is still running; the web UI will remain available")
	}

	atBackend := backend.NewATBackend(manager)
	esimManager, err := esim.NewManager(esim.ManagerOptions{
		DeviceID:  "mac-modem",
		Transport: "at",
		Modem:     manager,
		Backend:   atBackend,
	})
	if err != nil {
		log.Printf("eSIM manager unavailable: %v", err)
	} else {
		instance.installESIMManager(esimManager, false)
	}

	instance.loadSMSCache()
	go manager.CheckAllSMS()
	go instance.startCallPoller(rootCtx)
	go instance.startGPSPoller(rootCtx)
	go instance.syncGPSState()

	serveWithContext(rootCtx, instance, listen)
}

func (a *app) initUSBATESIMManager() {
	if manager, _ := a.currentESIMManager(); manager != nil {
		return
	}
	esimManager, err := esim.NewManager(esim.ManagerOptions{
		DeviceID:  "mac-usbat",
		Transport: "custom",
		SmartCardChannelFactory: func() (driver.SmartCardChannel, error) {
			return newUSBATESIMChannel(a.runATCommand), nil
		},
	})
	if err != nil {
		log.Printf("eSIM manager unavailable over USB AT: %v", err)
		return
	}
	if a.installESIMManager(esimManager, true) {
		log.Printf("eSIM manager is available over USB AT with profile switching enabled")
	}
}

func (a *app) currentESIMManager() (*esim.Manager, bool) {
	a.esimMu.RLock()
	defer a.esimMu.RUnlock()
	return a.esim, a.esimSwitchAllowed
}

func (a *app) installESIMManager(manager *esim.Manager, switchAllowed bool) bool {
	if manager == nil {
		return false
	}
	a.esimMu.Lock()
	defer a.esimMu.Unlock()
	if a.esim != nil {
		return false
	}
	a.esim = manager
	a.esimSwitchAllowed = switchAllowed
	return true
}

func serve(instance *app, listen string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveWithContext(ctx, instance, listen)
}

func serveWithContext(ctx context.Context, instance *app, listen string) {
	server := &http.Server{
		Addr:              listen,
		Handler:           instance.routes(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	if !instance.demo {
		go instance.startCellularPolicyGuard(ctx)
	}
	if instance.proxyGuard == nil {
		instance.proxyGuard = newProxyGuard()
	}
	if !instance.demo {
		go instance.startProxyGuard(ctx)
	}

	if !instance.demo {
		instance.usbATMu.RLock()
		portLabel := instance.port
		instance.usbATMu.RUnlock()
		log.Printf("DJOneHub is using %s", portLabel)
	}
	log.Printf("Open http://%s", listen)
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		if platformOpenExistingUI("http://" + listen) {
			return
		}
		log.Printf("HTTP listen failed: %v", err)
		return
	}
	openPlatformUI("http://" + listen)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP server stopped unexpectedly: %v", err)
		}
	case <-ctx.Done():
		log.Printf("DJOneHub is stopping")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown: %v", err)
		}
	}
}

func newDemoApp() *app {
	now := time.Now()
	return &app{
		demo:             true,
		port:             "Demo · Quectel EG25-G",
		smsPollInterval:  8 * time.Second,
		callPollInterval: 3 * time.Second,
		sms: []receivedSMS{
			{
				Sender:    "10086",
				Content:   "【DJOneHub 演示】本月套餐剩余流量 18.6GB。",
				Timestamp: now.Add(-18 * time.Minute),
			},
			{
				Sender:    "+44 7400 123456",
				Content:   "Your verification code is 482913. It expires in 10 minutes.",
				Code:      "482913",
				Timestamp: now.Add(-2 * time.Hour),
			},
		},
	}
}

func discoverATPort() (string, error) {
	var ports []string
	if detailed, err := enumerator.GetDetailedPortsList(); err == nil {
		ports = filterCandidateATPortDetails(detailed, runtime.GOOS)
	} else {
		log.Printf("detailed serial port enumeration failed, falling back to name filter: %v", err)
		rawPorts, listErr := serial.GetPortsList()
		if listErr != nil {
			return "", fmt.Errorf("list serial ports: %w", listErr)
		}
		ports = filterCandidateATPorts(rawPorts, runtime.GOOS)
	}
	return discoverATPortWith(
		ports,
		runtime.GOOS,
		2*time.Second,
		4*time.Second,
		8*time.Second,
		modem.ProbeIMEICached,
	)
}

func discoverATPortWith(
	ports []string,
	goos string,
	probeTimeout time.Duration,
	perPortCeiling time.Duration,
	totalBudget time.Duration,
	probe func(string, time.Duration) (string, error),
) (string, error) {
	candidates := append([]string(nil), ports...)
	sort.SliceStable(candidates, func(i, j int) bool {
		return portScore(candidates[i]) > portScore(candidates[j])
	})
	if len(candidates) == 0 {
		if goos == "windows" {
			return "", errors.New("no Windows COM ports found; install the module serial driver or pass -port COMx explicitly")
		}
		return "", errors.New("no Quectel/DJI USB serial ports found; pass -port /dev/cu.* explicitly")
	}
	if perPortCeiling <= 0 {
		perPortCeiling = probeTimeout + 2*time.Second
	}
	deadline := time.Time{}
	if totalBudget > 0 {
		deadline = time.Now().Add(totalBudget)
	}
	var attempted []string
	for _, port := range candidates {
		wait := perPortCeiling
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				log.Printf("AT serial discovery budget (%s) exhausted after probing %s", totalBudget, strings.Join(attempted, ", "))
				break
			}
			if remaining < wait {
				wait = remaining
			}
		}
		attempted = append(attempted, port)
		if probeATPortBounded(port, probeTimeout, wait, probe) {
			return port, nil
		}
	}
	return "", fmt.Errorf("no AT-capable port found among %s", strings.Join(attempted, ", "))
}

func probeATPortBounded(
	port string,
	probeTimeout time.Duration,
	hardWait time.Duration,
	probe func(string, time.Duration) (string, error),
) bool {
	type probeResult struct {
		err error
	}
	done := make(chan probeResult, 1)
	go func() {
		_, err := probe(port, probeTimeout)
		done <- probeResult{err: err}
	}()
	timer := time.NewTimer(hardWait)
	defer timer.Stop()
	select {
	case res := <-done:
		return res.err == nil
	case <-timer.C:
		log.Printf("AT serial probe hung on %s after %s; skipping", port, hardWait.Round(time.Millisecond))
		return false
	}
}

func hasModemSerialHint(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.Contains(lower, "quectel") ||
		strings.Contains(lower, "dji") ||
		strings.Contains(lower, "baiwang")
}

func isSupportedSerialUSBIdentity(vidHex, pidHex string) bool {
	parseHex := func(raw string) (int, bool) {
		trimmed := strings.TrimSpace(raw)
		trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0x"), "0X")
		if trimmed == "" {
			return 0, false
		}
		v, err := strconv.ParseUint(trimmed, 16, 16)
		if err != nil {
			return 0, false
		}
		return int(v), true
	}
	vid, okVID := parseHex(vidHex)
	pid, okPID := parseHex(pidHex)
	if !okVID || !okPID {
		return false
	}
	return isSupportedUSBModuleIdentity(vid, pid) || vid == quectelUSBVendorID
}

func filterCandidateATPortDetails(ports []*enumerator.PortDetails, goos string) []string {
	filtered := make([]string, 0, len(ports))
	for _, port := range ports {
		if port == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(port.Name))
		if name == "" {
			continue
		}
		if goos == "darwin" && strings.HasPrefix(name, "/dev/tty.") {
			// On macOS, /dev/tty.* dial-in devices duplicate /dev/cu.* and can
			// block waiting for carrier detect during startup probing.
			continue
		}
		if goos == "windows" && !strings.HasPrefix(name, "com") {
			continue
		}
		if port.IsUSB {
			if isSupportedSerialUSBIdentity(port.VID, port.PID) {
				filtered = append(filtered, port.Name)
			}
			continue
		}
		if hasModemSerialHint(name) || hasModemSerialHint(port.Product) {
			filtered = append(filtered, port.Name)
		}
	}
	return filtered
}

func filterCandidateATPorts(ports []string, goos string) []string {
	filtered := make([]string, 0, len(ports))
	for _, port := range ports {
		name := strings.ToLower(strings.TrimSpace(port))
		if name == "" {
			continue
		}
		if goos == "windows" {
			if strings.HasPrefix(name, "com") {
				filtered = append(filtered, port)
			}
			continue
		}
		if goos == "darwin" {
			if strings.HasPrefix(name, "/dev/tty.") {
				// On macOS, /dev/tty.* dial-in devices duplicate /dev/cu.* and can
				// block waiting for carrier detect during startup probing.
				continue
			}
			// Without USB VID/PID metadata on macOS, never blindly probe generic
			// /dev/cu.usbmodem* or /dev/cu.wchusbserial* ports: embedded USB-JTAG
			// / UART boards (e.g. ESP32) can wedge inside kernel close(fd).
			if hasModemSerialHint(name) {
				filtered = append(filtered, port)
			}
			continue
		}
		if strings.Contains(name, "usbmodem") ||
			strings.Contains(name, "usbserial") ||
			strings.Contains(name, "wchusbserial") ||
			hasModemSerialHint(name) {
			filtered = append(filtered, port)
		}
	}
	return filtered
}

func portScore(port string) int {
	name := strings.ToLower(port)
	if strings.Contains(name, "quectel") || strings.Contains(name, "dji") {
		return 100
	}
	if strings.Contains(name, "usbmodem") {
		return 80
	}
	if strings.Contains(name, "usbserial") {
		return 60
	}
	if strings.HasPrefix(name, "com") {
		return 50
	}
	return 0
}

func discoverDJIUSBDevice() *usbDeviceStatus {
	if device, ok := discoverDJIUSBDeviceNative(); ok {
		return device
	}
	out, err := exec.Command("ioreg", "-r", "-c", "IOUSBHostInterface", "-l", "-w", "0").Output()
	if err != nil {
		return nil
	}

	var device *usbDeviceStatus
	for _, block := range strings.Split(string(out), "\n\n") {
		vendorID, okVendor := intProperty(block, "idVendor")
		productID, okProduct := intProperty(block, "idProduct")
		if !okVendor || !okProduct || !isSupportedUSBModuleIdentity(vendorID, productID) {
			continue
		}
		if device == nil {
			device = &usbDeviceStatus{
				Product:    stringProperty(block, "USB Product Name"),
				Vendor:     stringProperty(block, "USB Vendor Name"),
				VendorID:   fmt.Sprintf("%04x", vendorID),
				ProductID:  fmt.Sprintf("%04x", productID),
				LocationID: formatHexProperty(block, "locationID"),
				Speed:      usbSpeedName(intPropertyOrZero(block, "USBSpeed")),
				Mode:       "vendor-specific USB mode",
			}
			if strings.TrimSpace(device.Product) == "" {
				device.Product = "DJI 4G Module"
			}
			if strings.TrimSpace(device.Vendor) == "" {
				device.Vendor = "DJI"
			}
		}
		ifaceNumber, okIface := intProperty(block, "bInterfaceNumber")
		if !okIface {
			continue
		}
		iface := usbInterfaceStatus{
			Number:    ifaceNumber,
			Class:     intPropertyOrZero(block, "bInterfaceClass"),
			Subclass:  intPropertyOrZero(block, "bInterfaceSubClass"),
			Protocol:  intPropertyOrZero(block, "bInterfaceProtocol"),
			Endpoints: intPropertyOrZero(block, "bNumEndpoints"),
		}
		device.Interfaces = append(device.Interfaces, iface)
	}
	if device == nil {
		return nil
	}
	sort.SliceStable(device.Interfaces, func(i, j int) bool {
		return device.Interfaces[i].Number < device.Interfaces[j].Number
	})
	if allVendorSpecific(device.Interfaces) {
		device.Mode = "vendor-specific QMI/diagnostic mode"
	}
	return device
}

func allVendorSpecific(interfaces []usbInterfaceStatus) bool {
	if len(interfaces) == 0 {
		return false
	}
	for _, iface := range interfaces {
		if iface.Class != 255 {
			return false
		}
	}
	return true
}

func intPropertyOrZero(block, name string) int {
	value, _ := intProperty(block, name)
	return value
}

func intProperty(block, name string) (int, bool) {
	pattern := regexp.MustCompile(`"` + regexp.QuoteMeta(name) + `"\s*=\s*(\d+)`)
	match := pattern.FindStringSubmatch(block)
	if len(match) != 2 {
		return 0, false
	}
	value, err := strconv.Atoi(match[1])
	return value, err == nil
}

func stringProperty(block, name string) string {
	pattern := regexp.MustCompile(`"` + regexp.QuoteMeta(name) + `"\s*=\s*"([^"]*)"`)
	match := pattern.FindStringSubmatch(block)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func formatHexProperty(block, name string) string {
	value, ok := intProperty(block, name)
	if !ok {
		return ""
	}
	return fmt.Sprintf("0x%x", value)
}

func usbSpeedName(speed int) string {
	switch speed {
	case 1:
		return "low-speed"
	case 2:
		return "full-speed"
	case 3:
		return "high-speed"
	case 4:
		return "super-speed"
	default:
		if speed == 0 {
			return ""
		}
		return fmt.Sprintf("speed-%d", speed)
	}
}

func (a *app) recordSMS(sender, content string, timestamp time.Time) {
	a.mergeSMS([]receivedSMS{{
		Sender: sender, Content: content, Timestamp: timestamp,
	}})
}

func (a *app) mergeSMS(messages []receivedSMS) (newCount int, total int) {
	newCount, total, _ = a.mergeSMSPersist(messages)
	return newCount, total
}

func (a *app) mergeSMSPersist(messages []receivedSMS) (newCount int, total int, persistErr error) {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	seen := make(map[string]bool, len(a.sms)+len(messages))
	for _, item := range a.sms {
		seen[smsCacheKey(item)] = true
	}
	for _, item := range messages {
		if item.Code == "" {
			item.Code = extractSMSCode(item.Content)
		}
		key := smsCacheKey(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		a.sms = append(a.sms, item)
		newCount++
	}
	sort.SliceStable(a.sms, func(i, j int) bool {
		return a.sms[i].Timestamp.After(a.sms[j].Timestamp)
	})
	if len(a.sms) > maxCachedSMS {
		a.sms = a.sms[:maxCachedSMS]
	}
	if newCount > 0 {
		persistErr = a.persistSMSCacheLocked()
	}
	return newCount, len(a.sms), persistErr
}

func smsCacheKey(item receivedSMS) string {
	return item.Sender + "\x00" + item.Content + "\x00" + item.Timestamp.Format(time.RFC3339Nano)
}

func (a *app) setSMSPollStatus(err error) {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	a.smsLastPoll = time.Now()
	if err != nil {
		a.smsLastPollError = err.Error()
		return
	}
	a.smsLastPollError = ""
}

func (a *app) startSMSPoller(ctx context.Context) {
	interval := a.smsPollInterval
	if interval <= 0 {
		interval = 8 * time.Second
	}
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := a.pollSMSOnce(); err != nil {
				a.edgeLogger().LogError("sms_poll", "SMS poll failed", err)
			} else {
				a.edgeLogger().Clear("sms_poll", "SMS poll recovered")
			}
			timer.Reset(interval)
		}
	}
}

func (a *app) pollSMSOnce() error {
	if a.demo || a.modem != nil {
		return nil
	}
	a.loadSMSCache()
	a.smsOperationMu.Lock()
	defer a.smsOperationMu.Unlock()
	if err := a.ensureUSBAT(); err != nil {
		a.setSMSPollStatus(err)
		return err
	}
	messages, err := a.readUSBATSMS()
	if err != nil {
		a.resetUSBATIfGone(err)
		a.setSMSPollStatus(err)
		return err
	}
	a.noteUSBATSuccess()
	newCount, total, persistErr := a.mergeSMSPersist(messages)
	if persistErr != nil {
		log.Printf("persist SMS cache failed (skipping ME auto cleanup to avoid data loss): %v", persistErr)
	} else if a.smsAutoCleanupME && len(messages) > 0 {
		before, after, cleanupErr := a.clearUSBATSMSMemory("ME")
		if cleanupErr != nil {
			log.Printf("auto cleanup ME SMS failed: %v", cleanupErr)
		} else if before != after {
			log.Printf("auto cleanup ME SMS: %d -> %d", before, after)
		}
	}
	a.setSMSPollStatus(nil)
	if newCount > 0 {
		log.Printf("SMS poll cached %d new message(s), total %d", newCount, total)
	}
	return nil
}

func (a *app) ensureUSBAT() error {
	if a.demo || a.modem != nil {
		return nil
	}
	if a.getUSBAT() != nil {
		return nil
	}
	if a.currentUSBDevice() == nil {
		a.usbATMu.Lock()
		a.port = "未检测到 DJI USB 设备"
		a.discoveryError = "DJI USB device is not connected"
		a.usbATMu.Unlock()
		return errors.New("DJI USB device is not connected")
	}
	a.usbATMu.RLock()
	backoffUntil := a.usbATBackoffUntil
	backoffErr := a.usbATBackoffErr
	a.usbATMu.RUnlock()
	if !backoffUntil.IsZero() && time.Now().Before(backoffUntil) {
		if backoffErr != "" {
			return fmt.Errorf("USB AT is cooling down after disconnect: %s", backoffErr)
		}
		return errors.New("USB AT is cooling down after disconnect")
	}

	// Serialize opens: a stuck libusb open must not freeze every caller.
	a.usbATOpenMu.Lock()
	if a.getUSBAT() != nil {
		a.usbATOpenMu.Unlock()
		return nil
	}
	dev, err := a.openUSBATWithTimeout()
	if err != nil {
		if strings.Contains(err.Error(), "open timed out") {
			// The stuck libusb call keeps running in the background; back off
			// so retries do not pile up while the module USB is unstable.
			a.usbATMu.Lock()
			a.usbATBackoffUntil = time.Now().Add(30 * time.Second)
			a.usbATBackoffErr = err.Error()
			a.usbATMu.Unlock()
		}
		a.usbATOpenMu.Unlock()
		return err
	}
	now := time.Now()
	a.usbATMu.Lock()
	a.usbAT = dev
	a.usbATOpenedAt = now
	a.usbATConsecutiveTimeouts = 0
	a.usbStaticValid = false
	a.usbStaticStatus = usbStaticStatus{}
	a.usbATBackoffUntil = time.Time{}
	a.usbATBackoffErr = ""
	a.port = dev.Description()
	a.discoveryError = ""
	a.usbATMu.Unlock()
	a.usbATOpenMu.Unlock()

	log.Printf("USB AT bridge opened on DJI %s", dev.Description())
	if changed, err := a.autoEnableMacAudioProfile(); err != nil {
		log.Printf("Mac audio profile check: %v", err)
	} else if changed {
		return nil
	}
	// The first open may fail while USB is re-enumerating. When a later poll
	// succeeds, rebuild the eSIM service that startup could not create, and run
	// slow DHCP/voice routines asynchronously outside usbATOpenMu.
	a.initUSBATESIMManager()
	go a.ensureCellularDHCPNonBlocking()
	go a.kickModuleVoice()
	return nil
}

// autoEnableMacAudioProfile restores UAC only after this installation explicitly
// saved iPhone/iPad mode. A newly installed App must never infer intent from a
// non-UAC USB tuple: that tuple may be an untouched factory module or a module
// configured by another tool.
func (a *app) autoEnableMacAudioProfile() (bool, error) {
	dev := a.getUSBAT()
	if a.demo || dev == nil {
		return false, nil
	}
	a.usbProfileMu.Lock()
	err := a.loadUSBProfileIntentLocked()
	armed := a.usbProfileMobileArmed
	a.usbProfileMu.Unlock()
	if err != nil {
		return false, err
	}
	if !armed {
		return false, nil
	}
	response, err := dev.Command(`AT+QCFG="usbcfg"`, 8*time.Second)
	if err != nil {
		return false, err
	}
	config, err := parseUSBConfig(response)
	if err != nil {
		return false, err
	}
	if config.uacEnabled() {
		return false, nil
	}
	if _, err := dev.Command(config.withUAC(true), 8*time.Second); err != nil {
		return false, err
	}
	a.usbProfileMu.Lock()
	a.usbProfileMobileArmed = false
	if err := a.persistUSBProfileIntentLocked(); err != nil {
		a.usbProfileMu.Unlock()
		return false, err
	}
	a.usbProfileMu.Unlock()
	if _, err := dev.Command("AT+CFUN=1,1", 3*time.Second); err != nil {
		return false, err
	}
	log.Printf("module arrived in iPhone/iPad mode; restoring Mac USB Audio and re-enumerating")
	a.markUSBATDetached("switching to Mac complete USB profile")
	return true, nil
}

const usbATOpenTimeout = 12 * time.Second

// openUSBATWithTimeout opens the USB AT bridge but never blocks the caller for
// longer than usbATOpenTimeout. libusb open/claim calls cannot be cancelled,
// so a slow attempt is tracked via usbATOpenInFlight to prevent overlapping
// libusb opens from fighting over the same USB interface.
func (a *app) openUSBATWithTimeout() (*usbAT, error) {
	a.usbATMu.Lock()
	if a.usbATOpenInFlight {
		a.usbATMu.Unlock()
		return nil, errors.New("USB AT open still in progress from previous attempt; waiting for libusb to settle")
	}
	a.usbATOpenInFlight = true
	a.usbATMu.Unlock()

	type openResult struct {
		dev *usbAT
		err error
	}
	done := make(chan openResult, 1)
	go func() {
		dev, err := openDJIUSBAT()
		done <- openResult{dev: dev, err: err}
	}()
	select {
	case res := <-done:
		a.usbATMu.Lock()
		a.usbATOpenInFlight = false
		a.usbATMu.Unlock()
		return res.dev, res.err
	case <-time.After(usbATOpenTimeout):
		go func() {
			res := <-done
			if res.dev != nil {
				res.dev.Close()
			}
			a.usbATMu.Lock()
			a.usbATOpenInFlight = false
			a.usbATMu.Unlock()
		}()
		return nil, errors.New("USB AT open timed out after 12s; the module USB may be unstable")
	}
}

func (a *app) noteUSBATSuccess() {
	a.usbATMu.Lock()
	a.usbATConsecutiveTimeouts = 0
	a.usbATMu.Unlock()
}

func (a *app) resetUSBATIfGone(err error) {
	if err == nil || a.getUSBAT() == nil {
		return
	}
	a.usbATMu.RLock()
	prevTimeouts := a.usbATConsecutiveTimeouts
	a.usbATMu.RUnlock()

	devicePresent := true
	if strings.Contains(strings.ToUpper(err.Error()), "USB AT COMMAND TIMED OUT") {
		devicePresent = a.currentUSBDevice() != nil
	}
	action, nextTimeouts := classifyUSBATError(err, prevTimeouts, devicePresent)
	switch action {
	case usbATActionCountTimeout:
		a.usbATMu.Lock()
		a.usbATConsecutiveTimeouts = nextTimeouts
		a.usbATMu.Unlock()
		log.Printf("USB AT transient timeout (%d/%d), keeping bridge open: %v",
			nextTimeouts, usbATTimeoutsBeforeDetach, err)
	case usbATActionDetach:
		a.markUSBATDetached(err.Error())
	}
}

// markUSBATDetached clears state belonging to a physically removed module.
// A later status/SMS poll will discover and open a newly connected module.
func (a *app) markUSBATDetached(reason string) {
	a.usbATMu.Lock()
	oldDev := a.usbAT
	a.usbAT = nil
	a.usbATOpenedAt = time.Time{}
	a.usbATConsecutiveTimeouts = 0
	a.usbStaticValid = false
	a.usbStaticStatus = usbStaticStatus{}
	a.usbDevice = nil
	a.port = "未检测到 DJI USB 设备"
	a.discoveryError = "DJI USB device is not connected"
	a.usbATBackoffUntil = time.Now().Add(2 * time.Second)
	a.usbATBackoffErr = reason
	a.usbATMu.Unlock()
	a.dhcpFailRounds.Store(0)

	if oldDev != nil {
		log.Printf("USB AT bridge detached; waiting for a new enumeration: %s", reason)
		oldDev.Close()
	}
	// A module reboot or re-enumeration can change USBCFG outside this process.
	// Do not keep reporting a previously cached "ready" state in that case.
	a.invalidateReadyModuleSetup()
	a.callMu.Lock()
	a.callConfigured = false
	a.callMu.Unlock()
	if manager, _ := a.currentESIMManager(); manager != nil {
		manager.NotifyModemReset()
	}
}

// startSignalRecovery runs a self-check loop that keeps the USB AT bridge
// open, watches cellular registration, and escalates through gentle recovery
// steps when the module loses the network for a sustained period.
func (a *app) startSignalRecovery(ctx context.Context) {
	const checkInterval = 8 * time.Second
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.signalRecoveryOnce()
		}
	}
}

func (a *app) signalRecoveryOnce() {
	if a.demo || a.modem != nil {
		return
	}
	// Always keep lock-screen unlock duration up to date even while USB AT is
	// reconnecting.
	a.updateConsoleLockState(time.Now())
	if err := a.ensureUSBAT(); err != nil {
		return
	}
	if a.getUSBAT() == nil {
		return
	}

	reg, signal, simReady, err := a.probeCellularHealth()
	if err != nil {
		// The USB AT channel itself broke; let the next cycle re-open it.
		a.resetUSBATIfGone(err)
		return
	}
	a.noteUSBATSuccess()
	if !simReady {
		if a.lostSignalCount > 0 {
			a.lostSignalCount = 0
		}
		a.edgeLogger().LogError("signal_no_sim", "cellular signal recovery skipped", errors.New("SIM is not ready"))
	} else if reg == 1 || reg == 5 {
		a.edgeLogger().Clear("signal_no_sim", "")
		a.edgeLogger().Clear("signal_lost_locked", "")
		if a.lostSignalCount > 0 {
			log.Printf("cellular signal recovered: registration=%d signal=%d dBm", reg, signal)
		}
		a.lostSignalCount = 0
		a.recoveryMu.Lock()
		a.signalRecoveryReboots = 0
		a.recoveryMu.Unlock()
	} else {
		a.edgeLogger().Clear("signal_no_sim", "")
		a.lostSignalCount++
		if a.lostSignalCount <= 4 || a.lostSignalCount%15 == 0 {
			log.Printf("cellular signal lost %d checks: registration=%d signal=%d dBm", a.lostSignalCount, reg, signal)
		}
		a.recoverSignal(reg, simReady)
	}

	// The USB network interface rarely drops by itself, so only re-check
	// DHCP every minute to avoid hammering networksetup.
	// While the adapter is missing with the screen unlocked, re-check every
	// cycle (8 s) so the post-unlock reboot does not wait a full minute.
	if a.cellularInterfaceNeedsAttention() || time.Since(a.lastNetworkCheck) >= 60*time.Second {
		a.lastNetworkCheck = time.Now()
		a.ensureCellularDHCP()
	}
}

// probeCellularHealth cheaply reads SIM readiness, registration, and signal
// without running the full status command set.
func (a *app) probeCellularHealth() (reg int, signalDBM int, simReady bool, err error) {
	dev := a.getUSBAT()
	if dev == nil {
		return 0, 0, false, errors.New("USB AT device is not open")
	}
	cpinResp, err := dev.Command("AT+CPIN?", 3*time.Second)
	if err != nil {
		return 0, 0, false, err
	}
	simReady = strings.Contains(strings.ToUpper(cpinResp), "READY")
	if !simReady {
		return 0, 0, false, nil
	}
	cregResp, err := dev.Command("AT+CREG?", 3*time.Second)
	if err != nil {
		return 0, 0, true, err
	}
	ceregResp, _ := dev.Command("AT+CEREG?", 3*time.Second)
	csqResp, _ := dev.Command("AT+CSQ", 3*time.Second)
	return firstNonZeroRegistration(cregResp, ceregResp), parseUSBATCSQDBM(csqResp), true, nil
}

// recoverSignal escalates step by step after the module has been without a
// network for several consecutive checks: re-attach, in-place radio cycle, and
// finally a lock-screen-gated, capped, exponentially backed-off module reboot.
func (a *app) recoverSignal(reg int, simReady bool) {
	a.recoveryMu.Lock()
	defer a.recoveryMu.Unlock()
	dev := a.getUSBAT()
	if dev == nil {
		return
	}
	now := time.Now()
	canReboot, locked, known := a.canAutoRebootModule(now, signalRecoveryMinUnlockGrace)
	sinceReboot := time.Duration(1<<62 - 1)
	if !a.lastModemReboot.IsZero() {
		sinceReboot = now.Sub(a.lastModemReboot)
	}
	sinceRadio := time.Duration(1<<62 - 1)
	if !a.lastRadioCycle.IsZero() {
		sinceRadio = now.Sub(a.lastRadioCycle)
	}
	step := decideSignalRecovery(signalRecoveryInput{
		LostCount:           a.lostSignalCount,
		RegStatus:           reg,
		SimReady:            simReady,
		CanAutoReboot:       canReboot,
		RebootsInEpisode:    a.signalRecoveryReboots,
		SinceLastReboot:     sinceReboot,
		SinceLastRadioCycle: sinceRadio,
	})
	switch step {
	case signalStepAttach:
		log.Printf("cellular signal recovery: forcing PS attach and automatic network selection (reg=%d)", reg)
		_, _ = dev.Command("AT+CGATT=1", 5*time.Second)
		_, _ = dev.Command("AT+COPS=0", 5*time.Second)
	case signalStepRadioCycle:
		a.lastRadioCycle = now
		if !canReboot && a.lostSignalCount >= 15 {
			a.edgeLogger().LogError("signal_lost_locked", "cellular signal recovery",
				fmt.Errorf("screen locked=%t known=%t; cycling radio instead of AT+CFUN=1,1 to avoid dropping en* adapter", locked, known))
		} else {
			log.Printf("cellular signal recovery: cycling radio (AT+CFUN=0 then 1)")
		}
		_, _ = dev.Command("AT+CFUN=0", 5*time.Second)
		time.Sleep(3 * time.Second)
		if current := a.getUSBAT(); current != nil {
			_, _ = current.Command("AT+CFUN=1", 10*time.Second)
		}
	case signalStepModuleReboot:
		a.lastModemReboot = now
		a.signalRecoveryReboots++
		log.Printf("cellular signal recovery: rebooting module (AT+CFUN=1,1; attempt %d/%d)", a.signalRecoveryReboots, signalRecoveryMaxReboots)
		_, _ = dev.Command("AT+CFUN=1,1", 3*time.Second)
		a.markUSBATDetached("cellular signal recovery reboot")
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/platform", a.platformInfo)
	mux.HandleFunc("GET /api/health", a.health)
	mux.HandleFunc("GET /api/status", a.status)
	mux.HandleFunc("GET /api/sms", a.listSMS)
	mux.HandleFunc("GET /api/sms/status", a.smsStatus)
	mux.HandleFunc("PATCH /api/sms/settings", a.updateSMSSettings)
	mux.HandleFunc("GET /api/sim/identity", a.simIdentity)
	mux.HandleFunc("POST /api/sms/send", a.sendSMS)
	mux.HandleFunc("POST /api/sms/refresh", a.refreshSMS)
	mux.HandleFunc("POST /api/sms/clear-module", a.clearModuleSMS)
	mux.HandleFunc("GET /api/calls/status", a.callStatus)
	mux.HandleFunc("POST /api/calls/reject", a.rejectCall)
	mux.HandleFunc("POST /api/calls/answer", a.answerCall)
	mux.HandleFunc("POST /api/calls/hangup", a.hangupCall)
	mux.HandleFunc("POST /api/calls/dtmf", a.dtmfCall)
	mux.HandleFunc("POST /api/calls/dial", a.dialCall)
	mux.HandleFunc("POST /api/calls/audio/start", a.audioStart)
	mux.HandleFunc("POST /api/calls/audio/stop", a.audioStop)
	mux.HandleFunc("POST /api/calls/audio/mute", a.audioMute)
	mux.HandleFunc("POST /api/calls/audio/record", a.audioRecord)
	mux.HandleFunc("POST /api/calls/audio/host/register", a.audioHostRegister)
	mux.HandleFunc("GET /api/calls/audio/host/config", a.audioHostConfig)
	mux.HandleFunc("GET /api/voice/status", a.voiceStatusAPI)
	mux.HandleFunc("POST /api/voice/provision", a.voiceProvisionAPI)
	mux.HandleFunc("GET /api/module/setup", a.moduleSetupStatusAPI)
	mux.HandleFunc("POST /api/module/setup", a.moduleSetupStartAPI)
	mux.HandleFunc("POST /api/voice/start", a.voiceStartAPI)
	mux.HandleFunc("POST /api/voice/stop", a.voiceStopAPI)
	mux.HandleFunc("GET /api/gps", a.gpsStatus)
	mux.HandleFunc("POST /api/gps/start", a.startGPS)
	mux.HandleFunc("POST /api/gps/stop", a.stopGPS)
	mux.HandleFunc("POST /api/gps/refresh", a.refreshGPS)
	mux.HandleFunc("POST /api/at", a.executeAT)
	mux.HandleFunc("GET /api/network", a.networkDiagnostic)
	mux.HandleFunc("GET /api/network/traffic", a.networkTraffic)
	mux.HandleFunc("GET /api/network/cellular-policy", a.getCellularPolicy)
	mux.HandleFunc("POST /api/network/cellular-policy", a.setCellularPolicy)
	mux.HandleFunc("GET /api/network/proxy-guard", a.getProxyGuard)
	mux.HandleFunc("POST /api/network/proxy-guard", a.setProxyGuard)
	mux.HandleFunc("POST /api/network/check-4g", a.check4GRoute)
	mux.HandleFunc("POST /api/network/check-proxy", a.checkProxyRoute)
	mux.HandleFunc("POST /api/network/usbnet", a.setUSBNetMode)
	mux.HandleFunc("POST /api/network/reboot-module", a.rebootModule)
	mux.HandleFunc("POST /api/system/wake", a.systemWake)
	mux.HandleFunc("GET /api/usb/profile", a.usbProfile)
	mux.HandleFunc("POST /api/usb/profile", a.setUSBProfile)
	mux.HandleFunc("GET /api/esim", a.esimOverview)
	mux.HandleFunc("GET /api/esim/notes", a.listESIMNotes)
	mux.HandleFunc("PUT /api/esim/notes", a.saveESIMNote)
	mux.HandleFunc("GET /api/esim/module-notes", a.listModuleESIMNotes)
	mux.HandleFunc("PUT /api/esim/module-notes", a.saveModuleESIMNote)
	mux.HandleFunc("GET /api/esim/health", a.esimHealth)
	mux.HandleFunc("POST /api/esim/phonebook/probe", a.probeESIMPhonebook)
	mux.HandleFunc("POST /api/esim/switch", a.switchESIM)
	mux.HandleFunc("PATCH /api/esim/profile", a.renameESIMProfile)
	mux.HandleFunc("DELETE /api/esim/profile", a.deleteESIMProfile)
	mux.HandleFunc("POST /api/esim/download", a.downloadESIMProfile)
	if runtime.GOOS == "windows" || a.webConsole {
		assets, err := fs.Sub(webAssets, "web")
		if err != nil {
			panic(fmt.Sprintf("open embedded web console: %v", err))
		}
		mux.Handle("/", http.FileServer(http.FS(assets)))
		return securityHeaders(mux)
	}

	// macOS 日常操作迁移到独立 App；根路径保留兼容提示。
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("DJOneHub 已迁移到 macOS 应用，请使用 DJOneHub App 完成全部操作。"))
	})
	return securityHeaders(mux)
}

func (a *app) platformInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":               appVersion,
		"os":                    runtime.GOOS,
		"web_console":           runtime.GOOS == "windows" || a.webConsole,
		"call_audio":            runtime.GOOS == "darwin",
		"direct_usb_at":         runtime.GOOS == "darwin",
		"esim_full":             runtime.GOOS == "darwin",
		"network_policy_native": runtime.GOOS == "darwin",
		"native_contacts":       runtime.GOOS == "darwin",
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// Local hardening: block DNS rebinding (non-loopback Host) and
		// cross-site browser requests, since the API can send SMS and run AT.
		if !isLoopbackHostHeader(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !isLoopbackHostHeader(u.Host) {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
			http.Error(w, "forbidden cross-site request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHostHeader(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *app) health(w http.ResponseWriter, _ *http.Request) {
	usbDevice := a.currentUSBDevice()
	esimManager, _ := a.currentESIMManager()
	a.usbATMu.RLock()
	portLabel := a.port
	discoveryErr := a.discoveryError
	a.usbATMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "port": portLabel, "esim_available": a.demo || esimManager != nil, "demo": a.demo,
		"usb_device": usbDevice, "discovery_error": discoveryErr,
	})
}

func (a *app) status(w http.ResponseWriter, _ *http.Request) {
	if a.demo {
		writeJSON(w, http.StatusOK, modem.DeviceStatus{
			IMEI:          "867400000000001",
			Firmware:      "EG25GGBR07A08M2G",
			ICCID:         "89860123456789012345",
			IMSI:          "460001234567890",
			Operator:      "中国移动",
			SimInserted:   true,
			SignalDBM:     -73,
			SignalRSRP:    -96,
			SignalRSRQ:    -9,
			RegStatus:     1,
			RegStatusText: "已注册",
			NetworkMode:   "LTE",
			NetworkDuplex: "FDD",
			RadioBand:     "B3",
			USBNetMode:    0,
		})
		return
	}
	if a.modem == nil {
		// A libusb handle may survive a physical unplug. Refresh the macOS USB
		// inventory before using it so the UI never reports a stale connection.
		usbDevice := a.currentUSBDevice()
		if a.getUSBAT() != nil && usbDevice == nil {
			a.markUSBATDetached("DJI USB device disconnected")
		}
		if err := a.ensureUSBAT(); err != nil {
			a.edgeLogger().LogError("usb_at_retry", "USB AT retry failed", err)
		} else {
			a.edgeLogger().Clear("usb_at_retry", "")
		}
		if a.getUSBAT() != nil {
			status, err := a.usbATStatus()
			if err == nil {
				a.noteUSBATSuccess()
				writeJSON(w, http.StatusOK, status)
				return
			}
			a.resetUSBATIfGone(err)
			a.edgeLogger().LogError("usb_at_status", "USB AT status failed", err)
		}
		a.usbATMu.RLock()
		discoveryErr := a.discoveryError
		a.usbATMu.RUnlock()
		summary := "未发现 AT 串口"
		operator := "未连接"
		network := "不可用"
		if usbDevice != nil {
			summary = fmt.Sprintf("%s %s (%s:%s)", usbDevice.Vendor, usbDevice.Product, usbDevice.VendorID, usbDevice.ProductID)
			operator = "已检测到 USB 设备"
			network = usbDevice.Mode
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"operator":        operator,
			"signal_dbm":      nil,
			"network_mode":    network,
			"sim_inserted":    false,
			"hardware_status": summary,
			"discovery_error": discoveryErr,
			"usb_device":      usbDevice,
		})
		return
	}
	writeJSON(w, http.StatusOK, a.modem.GetFullStatus())
}

func (a *app) currentUSBDevice() *usbDeviceStatus {
	if a.modem != nil || a.demo {
		a.usbATMu.RLock()
		dev := a.usbDevice
		a.usbATMu.RUnlock()
		return dev
	}
	usbDevice := discoverDJIUSBDevice()
	// Never retain the last successful scan: that is stale after an unplug.
	a.usbATMu.Lock()
	a.usbDevice = usbDevice
	a.usbATMu.Unlock()
	return usbDevice
}

func (a *app) usbATStatus() (modem.DeviceStatus, error) {
	dev := a.getUSBAT()
	if dev == nil {
		return modem.DeviceStatus{}, errors.New("USB AT device is not open")
	}
	cpinResp, cpinErr := dev.Command("AT+CPIN?", 3*time.Second)
	if cpinErr != nil {
		return modem.DeviceStatus{}, cpinErr
	}
	simInserted := strings.Contains(strings.ToUpper(cpinResp), "READY")

	a.usbATMu.RLock()
	cached := a.usbStaticStatus
	cacheValid := a.usbStaticValid
	a.usbATMu.RUnlock()

	if !cacheValid || (simInserted && (cached.ICCID == "" || cached.IMSI == "")) {
		if cached.Firmware == "" {
			if resp, err := dev.Command("ATI", 3*time.Second); err == nil {
				cached.Firmware = parseUSBATFirmware(resp)
			}
		}
		if cached.IMEI == "" {
			if resp, err := dev.Command("AT+GSN", 3*time.Second); err == nil {
				cached.IMEI = parseUSBATIMEI(resp)
			}
		}
		if simInserted {
			if resp, err := dev.Command("AT+QCCID", 3*time.Second); err == nil {
				cached.ICCID = parseUSBATPrefixed(resp, "+QCCID:")
			}
			if resp, err := dev.Command("AT+CIMI", 3*time.Second); err == nil {
				cached.IMSI = parseUSBATIMSI(resp)
			}
			if resp, err := dev.Command("AT+CGDCONT?", 3*time.Second); err == nil {
				cached.APN = parseUSBATAPN(resp)
			}
		}
		a.usbATMu.Lock()
		if a.usbAT == dev {
			a.usbStaticStatus = cached
			a.usbStaticValid = true
		}
		a.usbATMu.Unlock()
	}

	csqResp, _ := dev.Command("AT+CSQ", 3*time.Second)
	ceregResp, _ := dev.Command("AT+CEREG?", 3*time.Second)
	cregResp, _ := dev.Command("AT+CREG?", 3*time.Second)
	copsResp, _ := dev.Command("AT+COPS?", 3*time.Second)
	cgattResp, _ := dev.Command("AT+CGATT?", 3*time.Second)
	qnwinfoResp, _ := dev.Command("AT+QNWINFO", 3*time.Second)
	usbnetResp, _ := dev.Command(`AT+QCFG="usbnet"`, 3*time.Second)

	regStatus := firstNonZeroRegistration(ceregResp, cregResp)
	mode, duplex, band, channel := parseUSBATQNWInfo(qnwinfoResp)
	usbnetMode := -1
	if parsedMode, err := strconv.Atoi(parseUSBNetMode(usbnetResp)); err == nil {
		usbnetMode = parsedMode
	}
	status := modem.DeviceStatus{
		IMEI:          cached.IMEI,
		Firmware:      cached.Firmware,
		ICCID:         cached.ICCID,
		IMSI:          cached.IMSI,
		APN:           cached.APN,
		Operator:      modem.NormalizeServingOperatorName(parseUSBATOperator(copsResp), cached.IMSI),
		SimInserted:   simInserted,
		PSAttached:    parseUSBATPSAttached(cgattResp),
		SignalDBM:     parseUSBATCSQDBM(csqResp),
		RegStatus:     regStatus,
		RegStatusText: registrationText(regStatus),
		NetworkMode:   mode,
		NetworkDuplex: duplex,
		RadioBand:     band,
		RadioChannel:  channel,
		USBNetMode:    usbnetMode,
	}
	if status.Operator == "" && strings.Contains(copsResp, "CHN-UNICOM") {
		status.Operator = "中国联通"
	}
	return status, nil
}

func parseUSBATFirmware(resp string) string {
	lines := splitATLines(resp)
	var useful []string
	for _, line := range lines {
		up := strings.ToUpper(line)
		if strings.HasPrefix(up, "ATI") || up == "OK" {
			continue
		}
		useful = append(useful, line)
	}
	return strings.Join(useful, " · ")
}

func splitATLines(resp string) []string {
	resp = strings.ReplaceAll(resp, "\r", "\n")
	raw := strings.Split(resp, "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func parseUSBATPrefixed(resp, prefix string) string {
	for _, line := range splitATLines(resp) {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func parseUSBATIMSI(resp string) string {
	for _, line := range splitATLines(resp) {
		up := strings.ToUpper(line)
		if up == "OK" || strings.HasPrefix(up, "AT") {
			continue
		}
		if _, err := strconv.ParseUint(line, 10, 64); err == nil && len(line) >= 5 {
			return line
		}
	}
	return ""
}

func parseUSBATCSQDBM(resp string) int {
	re := regexp.MustCompile(`\+CSQ:\s*(\d+),`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return 0
	}
	rssi, err := strconv.Atoi(match[1])
	if err != nil || rssi == 99 {
		return 0
	}
	return -113 + 2*rssi
}

func parseUSBATOperator(resp string) string {
	re := regexp.MustCompile(`\+COPS:\s*\d+,\d+,"([^"]*)"`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func firstNonZeroRegistration(responses ...string) int {
	for _, resp := range responses {
		re := regexp.MustCompile(`\+(?:CE)?REG:\s*\d+,(\d+)`)
		match := re.FindStringSubmatch(resp)
		if len(match) != 2 {
			continue
		}
		status, err := strconv.Atoi(match[1])
		if err == nil && status != 0 {
			return status
		}
	}
	return 0
}

func registrationText(status int) string {
	switch status {
	case 1:
		return "已注册"
	case 5:
		return "漫游注册"
	case 2:
		return "搜索中"
	case 3:
		return "注册被拒绝"
	default:
		return "未注册"
	}
}

func parseUSBATQNWInfo(resp string) (mode, duplex, band string, channel uint32) {
	re := regexp.MustCompile(`\+QNWINFO:\s*"([^"]*)","[^"]*","([^"]*)",(\d+)`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 4 {
		return "", "", "", 0
	}
	mode = match[1]
	radio := match[2]
	if strings.Contains(strings.ToUpper(mode), "FDD") {
		duplex = "FDD"
		mode = strings.TrimSpace(strings.TrimPrefix(mode, "FDD"))
	}
	if strings.Contains(strings.ToUpper(mode), "TDD") {
		duplex = "TDD"
		mode = strings.TrimSpace(strings.TrimPrefix(mode, "TDD"))
	}
	band = strings.TrimPrefix(radio, "LTE ")
	if value, err := strconv.ParseUint(match[3], 10, 32); err == nil {
		channel = uint32(value)
	}
	return mode, duplex, band, channel
}

func (a *app) readUSBATSMS() ([]receivedSMS, error) {
	dev := a.getUSBAT()
	if dev == nil {
		return nil, errors.New("USB AT device is not open")
	}
	if _, err := dev.Command("AT+CMGF=0", 3*time.Second); err != nil {
		return nil, fmt.Errorf("set SMS PDU mode: %w", err)
	}
	memories := []string{"SM", "ME"}
	seen := make(map[string]bool)
	messages := make([]receivedSMS, 0)
	var errs []string
	for _, memory := range memories {
		items, err := a.readUSBATSMSFromMemory(dev, memory)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", memory, err))
			continue
		}
		for _, item := range items {
			key := item.Sender + "\x00" + item.Content + "\x00" + item.Timestamp.Format(time.RFC3339Nano)
			if seen[key] {
				continue
			}
			seen[key] = true
			messages = append(messages, item)
		}
	}
	if len(messages) == 0 && len(errs) == len(memories) {
		return nil, fmt.Errorf("list SMS failed: %s", strings.Join(errs, "; "))
	}
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].Timestamp.After(messages[j].Timestamp)
	})
	return messages, nil
}

func (a *app) readUSBATSMSFromMemory(dev *usbAT, memory string) ([]receivedSMS, error) {
	if _, err := dev.Command(fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, memory, memory, memory), 5*time.Second); err != nil {
		return nil, fmt.Errorf("select storage: %w", err)
	}
	resp, err := dev.Command("AT+CMGL=4", 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("list SMS: %w", err)
	}
	pdus := parseUSBATCMGL(resp)
	messages := make([]receivedSMS, 0, len(pdus))
	for _, item := range pdus {
		msg, concat, err := decodeUSBATPDU(item.header, item.pdu)
		if err != nil {
			messages = append(messages, receivedSMS{
				Sender:    "PDU",
				Content:   fmt.Sprintf("[短信解析失败] %v\n%s", err, item.pdu),
				Timestamp: time.Now(),
			})
			continue
		}
		if concat.IsConcat {
			if a.smsReassembler == nil {
				a.smsReassembler = smscodec.NewReassembler()
			}
			complete, content := a.smsReassembler.Add(msg.Sender, concat, msg.Content)
			if !complete {
				continue
			}
			msg.Content = content
			log.Printf("USB AT long SMS reassembled: sender=%s segments=%d", msg.Sender, concat.Total)
		}
		messages = append(messages, msg)
	}
	if a.smsReassembler != nil {
		a.smsReassembler.Cleanup(10 * time.Minute)
	}
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].Timestamp.After(messages[j].Timestamp)
	})
	return messages, nil
}

func (a *app) clearUSBATSMSMemory(memory string) (before, after int, err error) {
	dev := a.getUSBAT()
	if dev == nil {
		return 0, 0, errors.New("USB AT device is not open")
	}
	resp, err := dev.Command(fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, memory, memory, memory), 5*time.Second)
	if err != nil {
		return 0, 0, fmt.Errorf("select storage: %w", err)
	}
	before = parseUSBATCPMSUsed(resp)
	if _, err := dev.Command("AT+CMGD=1,4", 20*time.Second); err != nil {
		return before, 0, fmt.Errorf("delete messages: %w", err)
	}
	resp, err = dev.Command(fmt.Sprintf(`AT+CPMS="%s","%s","%s"`, memory, memory, memory), 5*time.Second)
	if err != nil {
		return before, 0, fmt.Errorf("recheck storage: %w", err)
	}
	after = parseUSBATCPMSUsed(resp)
	return before, after, nil
}

type smsStorageClearResult struct {
	Memory string `json:"memory"`
	Before int    `json:"before"`
	After  int    `json:"after"`
}

// clearAllUSBATSMS removes messages from both stores surfaced by readUSBATSMS.
// The previous implementation only cleared ME while the inbox also showed SM,
// which made a successful delete look like it had done nothing.
func (a *app) clearAllUSBATSMS() ([]smsStorageClearResult, error) {
	results := make([]smsStorageClearResult, 0, 2)
	for _, memory := range []string{"SM", "ME"} {
		before, after, err := a.clearUSBATSMSMemory(memory)
		if err != nil {
			return results, fmt.Errorf("clear %s SMS: %w", memory, err)
		}
		results = append(results, smsStorageClearResult{
			Memory: memory,
			Before: before,
			After:  after,
		})
	}
	return results, nil
}

func (a *app) clearSMSCache() {
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	a.sms = nil
	if err := a.persistSMSCacheLocked(); err != nil {
		log.Printf("clear persisted SMS cache failed: %v", err)
	}
}

func parseUSBATCPMSUsed(resp string) int {
	re := regexp.MustCompile(`\+CPMS:\s*(\d+),`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return 0
	}
	used, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return used
}

type usbATSMSPDU struct {
	header string
	pdu    string
}

func parseUSBATCMGL(resp string) []usbATSMSPDU {
	lines := splitATLines(resp)
	var out []usbATSMSPDU
	for i := 0; i < len(lines)-1; i++ {
		if !strings.HasPrefix(lines[i], "+CMGL:") {
			continue
		}
		next := strings.TrimSpace(lines[i+1])
		if !smscodec.IsHexString(next) {
			continue
		}
		pdu, _ := smscodec.TrimFullPDUHexByATHeader(next, lines[i])
		out = append(out, usbATSMSPDU{header: lines[i], pdu: pdu})
		i++
	}
	return out
}

func decodeUSBATPDU(header, pduHex string) (receivedSMS, smscodec.ConcatInfo, error) {
	raw := strings.TrimSpace(pduHex)
	if trimmed, ok := smscodec.TrimFullPDUHexByATHeader(raw, header); ok {
		raw = trimmed
	}
	full, err := hex.DecodeString(raw)
	if err != nil {
		return receivedSMS{}, smscodec.ConcatInfo{}, err
	}
	if len(full) < 2 {
		return receivedSMS{}, smscodec.ConcatInfo{}, errors.New("PDU too short")
	}
	smscLen := int(full[0])
	tpduOffset := 1 + smscLen
	if tpduOffset >= len(full) {
		return receivedSMS{}, smscodec.ConcatInfo{}, errors.New("PDU has invalid SMSC length")
	}
	sender, content, timestamp, concat, err := smscodec.DecodeDeliverTPDU(full[tpduOffset:])
	if err != nil {
		return receivedSMS{}, smscodec.ConcatInfo{}, err
	}
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	return receivedSMS{Sender: sender, Content: content, Timestamp: timestamp}, concat, nil
}

func (a *app) listSMS(w http.ResponseWriter, _ *http.Request) {
	a.smsMu.RLock()
	items := append([]receivedSMS(nil), a.sms...)
	a.smsMu.RUnlock()
	if items == nil {
		items = []receivedSMS{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (a *app) smsStatus(w http.ResponseWriter, _ *http.Request) {
	a.smsMu.RLock()
	lastPoll := a.smsLastPoll
	lastPollError := a.smsLastPollError
	count := len(a.sms)
	a.smsMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"count":           count,
		"polling":         !a.demo && a.modem == nil,
		"poll_interval_s": int(a.smsPollInterval.Seconds()),
		"auto_cleanup_me": a.smsAutoCleanupME,
		"last_poll":       lastPoll,
		"last_poll_error": lastPollError,
	})
}

func (a *app) updateSMSSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AutoCleanupME *bool `json:"auto_cleanup_me"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.AutoCleanupME == nil {
		writeError(w, http.StatusBadRequest, "auto_cleanup_me is required")
		return
	}
	a.smsOperationMu.Lock()
	a.smsAutoCleanupME = *body.AutoCleanupME
	a.smsOperationMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"auto_cleanup_me": a.smsAutoCleanupME})
}

func (a *app) simIdentity(w http.ResponseWriter, r *http.Request) {
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]string{"phone_number": "+8613800138000"})
		return
	}
	a.smsOperationMu.Lock()
	defer a.smsOperationMu.Unlock()
	if err := a.ensureUSBAT(); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	response, err := a.runATCommand("AT+CNUM", 3*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"phone_number": parseCNUM(response)})
}

func parseCNUM(response string) string {
	for _, line := range strings.Split(response, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "+CNUM:") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(line[len("+CNUM:"):]), ",")
		if len(fields) < 2 {
			continue
		}
		raw := strings.Trim(strings.TrimSpace(fields[1]), `"`)
		digits := regexp.MustCompile(`[^0-9+]`).ReplaceAllString(raw, "")
		if len(strings.TrimPrefix(digits, "+")) >= 5 {
			return digits
		}
	}
	return ""
}

func (a *app) refreshSMS(w http.ResponseWriter, _ *http.Request) {
	if a.demo {
		writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
		return
	}
	if a.modem == nil {
		if err := a.pollSMSOnce(); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		a.smsMu.RLock()
		count := len(a.sms)
		a.smsMu.RUnlock()
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "count": count})
		return
	}
	go a.modem.CheckAllSMS()
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (a *app) clearModuleSMS(w http.ResponseWriter, _ *http.Request) {
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]any{"cleared": true, "before": 0, "after": 0, "storages": []string{"SM", "ME"}})
		return
	}
	if a.modem != nil {
		writeError(w, http.StatusServiceUnavailable, "module SMS cleanup is only available through USB AT")
		return
	}
	if err := a.ensureUSBAT(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "AT serial port is unavailable: "+err.Error())
		return
	}
	a.smsOperationMu.Lock()
	defer a.smsOperationMu.Unlock()
	results, err := a.clearAllUSBATSMS()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	before, after := 0, 0
	for _, result := range results {
		before += result.Before
		after += result.After
	}
	// The inbox is a local cache so it can continue showing messages after
	// automatic ME cleanup. A manual delete is explicit, therefore remove the
	// matching cached view as well instead of making the UI appear unchanged.
	a.clearSMSCache()
	writeJSON(w, http.StatusOK, map[string]any{
		"cleared":  true,
		"before":   before,
		"after":    after,
		"storages": results,
	})
}

func (a *app) runATCommand(command string, timeout time.Duration) (string, error) {
	if a.demo {
		responses := map[string]string{
			"AT":                 "OK",
			"AT+CSQ":             "+CSQ: 22,99\r\nOK",
			"AT+COPS?":           "+COPS: 0,0,\"China Mobile\",7\r\nOK",
			"AT+QNWINFO":         "+QNWINFO: \"FDD LTE\",\"46000\",\"LTE BAND 3\",1650\r\nOK",
			"AT+QCFG=\"USBNET\"": "+QCFG: \"usbnet\",1\r\nOK",
			"AT+QCFG=\"USBCFG\"": "+QCFG: \"usbcfg\",0x2C7C,0x0125,1,1,1,1,1,0,0\r\nOK",
			"AT+CGDCONT?":        "+CGDCONT: 1,\"IPV4V6\",\"3gnet\",\"0.0.0.0\",0,0,0,0\r\nOK",
			"AT+CGACT?":          "+CGACT: 1,1\r\nOK",
			"AT+CGPADDR=1":       "+CGPADDR: 1,\"10.23.45.67\"\r\nOK",
		}
		response := responses[strings.ToUpper(strings.TrimSpace(command))]
		if response == "" {
			response = "OK"
		}
		return response, nil
	}
	if a.modem == nil {
		if err := a.ensureUSBAT(); err != nil {
			return "", err
		}
		dev := a.getUSBAT()
		if dev == nil {
			return "", errors.New("AT serial port is unavailable")
		}
		response, err := dev.Command(command, timeout)
		if err != nil {
			a.resetUSBATIfGone(err)
		} else {
			a.noteUSBATSuccess()
		}
		return response, err
	}
	return a.modem.ExecuteAT(command, timeout)
}

func (a *app) sendSMS(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone   string `json:"phone"`
		Message string `json:"message"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Phone) == "" || strings.TrimSpace(body.Message) == "" {
		writeError(w, http.StatusBadRequest, "phone and message are required")
		return
	}
	if a.demo {
		a.recordSMS("已发送至 "+body.Phone, body.Message, time.Now())
		writeJSON(w, http.StatusOK, map[string]any{"sent": true, "segments": 1})
		return
	}
	segments, err := a.sendTextSMS(body.Phone, body.Message)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "segments": segments})
}

func (a *app) sendTextSMS(phone, message string) (int, error) {
	if a.modem == nil {
		return a.sendUSBATSMS(phone, message)
	}
	if err := a.modem.SendSMSWithOptions(phone, message, smsSubmitOptions(message)); err != nil {
		return 0, err
	}
	return 1, nil
}

func (a *app) sendUSBATSMS(phone, message string) (int, error) {
	a.smsSendMu.Lock()
	defer a.smsSendMu.Unlock()

	if err := a.ensureUSBAT(); err != nil {
		return 0, err
	}
	dev := a.getUSBAT()
	if dev == nil {
		return 0, errors.New("AT serial port is unavailable")
	}

	modeResponse, err := dev.Command("AT+CMGF=0", 5*time.Second)
	if err != nil {
		a.resetUSBATIfGone(err)
		return 0, fmt.Errorf("set SMS PDU mode: %w", err)
	}
	if !atProbeSucceeded(modeResponse) {
		return 0, fmt.Errorf("set SMS PDU mode failed: %s", modeResponse)
	}

	tpdus, tpduLengths, err := smscodec.BuildSubmitTPDUsWithOptions(phone, message, smsSubmitOptions(message))
	if err != nil {
		return 0, fmt.Errorf("build SMS PDU: %w", err)
	}
	for i, tpdu := range tpdus {
		pdu := append([]byte{0x00}, tpdu...)
		payload := []byte(strings.ToUpper(hex.EncodeToString(pdu)) + "\x1a")
		response, sendErr := dev.CommandWithPrompt(
			fmt.Sprintf("AT+CMGS=%d", tpduLengths[i]),
			payload,
			45*time.Second,
		)
		if sendErr != nil {
			a.resetUSBATIfGone(sendErr)
			return i, fmt.Errorf("send SMS segment %d/%d: %w", i+1, len(tpdus), sendErr)
		}
		if atResponseIsError(response) || !strings.Contains(response, "+CMGS:") || !atProbeSucceeded(response) {
			return i, fmt.Errorf("send SMS segment %d/%d failed: %s", i+1, len(tpdus), response)
		}
		if i+1 < len(tpdus) {
			time.Sleep(500 * time.Millisecond)
		}
	}
	return len(tpdus), nil
}

func smsSubmitOptions(message string) smscodec.SubmitOptions {
	for _, r := range message {
		if r > 127 {
			return smscodec.SubmitOptions{Encoding: smscodec.SMSEncodingUCS2}
		}
	}
	return smscodec.SubmitOptions{}
}

func (a *app) executeAT(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Command string `json:"command"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(body.Command)), "AT") {
		writeError(w, http.StatusBadRequest, "command must start with AT")
		return
	}
	if a.demo {
		response, _ := a.runATCommand(body.Command, 20*time.Second)
		writeJSON(w, http.StatusOK, map[string]string{"response": response})
		return
	}
	response, err := a.runATCommand(body.Command, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"response": response})
}

func (a *app) networkDiagnostic(w http.ResponseWriter, _ *http.Request) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("network diagnostic panic: %v", recovered)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("network diagnostic failed: %v", recovered))
		}
	}()
	raw := make(map[string]string)
	errs := make(map[string]string)
	diag := networkDiagnostic{
		USBDevice:     a.currentUSBDevice(),
		MacInterfaces: discoverMacNetworkInterfaces(),
		DefaultRoute:  discoverMacDefaultRoute(),
		Raw:           raw,
		Errors:        errs,
	}
	diag.USBNetworkPresent = hasLikelyUSBNetworkInterface(diag.MacInterfaces)

	commands := map[string]string{
		"usbnet":  `AT+QCFG="usbnet"`,
		"usbcfg":  `AT+QCFG="usbcfg"`,
		"cgdcont": `AT+CGDCONT?`,
		"cgact":   `AT+CGACT?`,
		"cgpaddr": `AT+CGPADDR=1`,
	}
	for key, command := range commands {
		resp, err := a.runATCommand(command, 8*time.Second)
		if err != nil {
			errs[key] = err.Error()
			continue
		}
		raw[key] = resp
	}

	diag.USBNetMode = parseUSBNetMode(raw["usbnet"])
	diag.USBCfg = parseUSBATPrefixed(raw["usbcfg"], "+QCFG:")
	diag.PDPContexts = parsePDPContexts(raw["cgdcont"])
	diag.ActiveContexts = parseActivePDPContexts(raw["cgact"])
	diag.PDPAddresses = parsePDPAddresses(raw["cgpaddr"])
	if len(errs) == 0 {
		diag.Errors = nil
	}
	writeJSON(w, http.StatusOK, diag)
}

func (a *app) networkTraffic(w http.ResponseWriter, _ *http.Request) {
	snapshot := networkTrafficSnapshot{
		SampledAtMS: time.Now().UnixMilli(),
	}
	if policy, err := a.cellularPolicyStatus(); err == nil && policy.ForceOff {
		snapshot.Error = "4G 已关闭"
		writeJSON(w, http.StatusOK, snapshot)
		return
	}

	interfaces := discoverMacNetworkInterfaces()
	name := selectUSBTrafficInterface(interfaces, discoverMacDefaultRoute())
	if name == "" {
		writeJSON(w, http.StatusOK, snapshot)
		return
	}
	counters, err := discoverMacInterfaceCounters()
	if err != nil {
		snapshot.Interface = name
		snapshot.Error = err.Error()
		writeJSON(w, http.StatusOK, snapshot)
		return
	}
	current, ok := counters[name]
	if !ok {
		snapshot.Interface = name
		snapshot.Error = "未读取到网卡计数"
		writeJSON(w, http.StatusOK, snapshot)
		return
	}

	a.trafficMu.Lock()
	if a.trafficBaselines == nil {
		a.trafficBaselines = make(map[string]networkByteCounters)
	}
	baseline, exists := a.trafficBaselines[name]
	if !exists || current.RX < baseline.RX || current.TX < baseline.TX {
		baseline = current
		a.trafficBaselines[name] = baseline
	}
	a.trafficMu.Unlock()

	snapshot.Available = true
	snapshot.Interface = name
	snapshot.RXBytes = current.RX
	snapshot.TXBytes = current.TX
	snapshot.SessionRX, snapshot.SessionTX, snapshot.SessionTotal = sessionTrafficFromCounters(current, baseline)
	writeJSON(w, http.StatusOK, snapshot)
}

func sessionTrafficFromCounters(current, baseline networkByteCounters) (rx, tx, total uint64) {
	rx = current.RX - baseline.RX
	tx = current.TX - baseline.TX
	return rx, tx, rx + tx
}

func (a *app) check4GRoute(w http.ResponseWriter, _ *http.Request) {
	route := discoverMacDefaultRoute()
	interfaces := discoverMacNetworkInterfaces()
	services, _ := discoverMacNetworkServices()
	ports := discoverMacHardwarePorts()
	cellularDevs := djiCellularDevices(services, ports)

	var active *macNetInterface
	for i := range interfaces {
		if interfaces[i].Name == route.Interface {
			active = &interfaces[i]
			break
		}
	}
	if route.Interface == "" {
		writeJSON(w, http.StatusOK, networkCheckResult{
			OK:      false,
			Summary: "未读取到默认出口",
			Detail:  "macOS 没有返回 default route",
		})
		return
	}
	is4G := cellularDevs[route.Interface]
	if !is4G && len(cellularDevs) == 0 && active != nil && active.Name != "en0" && active.Kind == "ethernet" {
		// Fallback only when macOS reports no named DJI cellular service/port at all.
		is4G = isLocallyAdministeredMAC(active.MAC)
	}
	if is4G && active != nil && active.Status == "active" {
		writeJSON(w, http.StatusOK, networkCheckResult{
			OK:      true,
			Summary: "当前正在走 4G 模块",
			Detail:  fmt.Sprintf("默认出口 %s -> %s，IP %s", route.Interface, route.Gateway, active.IPv4),
		})
		return
	}
	detail := fmt.Sprintf("默认出口 %s -> %s", route.Interface, route.Gateway)
	if active != nil && active.IPv4 != "" {
		detail += "，IP " + active.IPv4
	}
	writeJSON(w, http.StatusOK, networkCheckResult{
		OK:      false,
		Summary: "当前没有优先走 4G 模块",
		Detail:  detail,
	})
}

func (a *app) checkProxyRoute(w http.ResponseWriter, _ *http.Request) {
	proxyURL, _ := url.Parse("http://127.0.0.1:7890")
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}
	req, err := http.NewRequest(http.MethodHead, "https://www.google.com/generate_204", nil)
	if err != nil {
		writeJSON(w, http.StatusOK, networkCheckResult{OK: false, Summary: "代理检测请求创建失败", Detail: err.Error()})
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusOK, networkCheckResult{
			OK:      false,
			Summary: "代理未打通",
			Detail:  "127.0.0.1:7890 代理访问失败：" + err.Error(),
		})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || (resp.StatusCode >= 200 && resp.StatusCode < 400) {
		writeJSON(w, http.StatusOK, networkCheckResult{
			OK:      true,
			Summary: "代理已打通",
			Detail:  fmt.Sprintf("127.0.0.1:7890 -> google generate_204 返回 %s", resp.Status),
		})
		return
	}
	writeJSON(w, http.StatusOK, networkCheckResult{
		OK:      false,
		Summary: "代理响应异常",
		Detail:  fmt.Sprintf("127.0.0.1:7890 返回 %s", resp.Status),
	})
}

type macNetworkService struct {
	Name         string
	HardwarePort string
	Device       string
	Disabled     bool
}

func discoverMacNetworkServices() ([]macNetworkService, error) {
	if services, ok := discoverMacNetworkServicesNative(); ok {
		return services, nil
	}
	out, err := exec.Command("/usr/sbin/networksetup", "-listnetworkserviceorder").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("读取 macOS 网络服务失败: %s", strings.TrimSpace(string(out)))
	}
	return parseMacNetworkServices(string(out)), nil
}

func parseMacNetworkServices(output string) []macNetworkService {
	header := regexp.MustCompile(`^\((\*|\d+)\)\s+(.+)$`)
	detail := regexp.MustCompile(`^\(Hardware Port:\s*([^,]+),\s*Device:\s*([^)]+)\)$`)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	var services []macNetworkService
	for index := 0; index+1 < len(lines); index++ {
		match := header.FindStringSubmatch(strings.TrimSpace(lines[index]))
		if len(match) != 3 {
			continue
		}
		info := detail.FindStringSubmatch(strings.TrimSpace(lines[index+1]))
		if len(info) != 3 {
			continue
		}
		services = append(services, macNetworkService{
			Name:         strings.TrimSpace(match[2]),
			HardwarePort: strings.TrimSpace(info[1]),
			Device:       strings.TrimSpace(info[2]),
			Disabled:     match[1] == "*",
		})
	}
	return services
}

func isDJICellularService(service macNetworkService) bool {
	port := strings.ToLower(strings.TrimSpace(service.HardwarePort))
	name := strings.ToLower(strings.TrimSpace(service.Name))
	matchesBaiwang := strings.Contains(port, "baiwang") || strings.Contains(name, "baiwang")
	return matchesBaiwang && regexp.MustCompile(`^en\d+$`).MatchString(service.Device)
}

func setMacNetworkServiceEnabled(name string, enabled bool) error {
	value := "off"
	if enabled {
		value = "on"
	}
	out, err := exec.Command("/usr/sbin/networksetup", "-setnetworkserviceenabled", name, value).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

func renewMacNetworkServiceDHCP(name string) error {
	out, err := exec.Command("/usr/sbin/networksetup", "-setdhcp", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

// ensureCellularDHCPNonBlocking triggers ensureCellularDHCP only if no repair
// round is already running, preventing queued back-to-back 30 s DHCP stalls.
func (a *app) ensureCellularDHCPNonBlocking() {
	if a.demo || a.modem != nil {
		return
	}
	if !a.networkRepairMu.TryLock() {
		return
	}
	defer a.networkRepairMu.Unlock()
	a.ensureCellularDHCPLocked()
}

// ensureCellularDHCP renews DHCP on the DJI cellular network service when its
// USB network interface has no usable IPv4 address. It runs after the USB AT
// bridge reopens so a re-enumerated module regains its 4G fallback route
// without user interaction.
func (a *app) ensureCellularDHCP() {
	if a.demo || a.modem != nil {
		return
	}
	a.networkRepairMu.Lock()
	defer a.networkRepairMu.Unlock()
	a.ensureCellularDHCPLocked()
}

func (a *app) ensureCellularDHCPLocked() {

	services, err := discoverMacNetworkServices()
	if err != nil {
		log.Printf("cellular DHCP repair: %v", err)
		return
	}
	// Find the DJI cellular network service. macOS may name it differently on
	// a fresh machine ("Baiwang", "Baiwang 2", localized variants), and it may
	// also be disabled, in which case DHCP renewals never apply.
	var target, device string
	for _, service := range services {
		if !isDJICellularService(service) {
			continue
		}
		if service.Disabled {
			log.Printf("cellular DHCP repair: enabling disabled DJI cellular service %s", service.Name)
			if err := setMacNetworkServiceEnabled(service.Name, true); err != nil {
				log.Printf("cellular DHCP repair: enable %s failed: %v", service.Name, err)
				continue
			}
		}
		target = service.Name
		device = service.Device
		break
	}
	// No service yet: on a machine that never saw this module, macOS may not
	// have created a network service for the modem's USB adapter. Create one
	// so DHCP can be renewed automatically.
	if target == "" {
		device = findUnprovisionedUSBModemInterface(services)
		if device == "" {
			log.Printf("cellular DHCP repair: no DJI cellular network service and no unprovisioned USB interface")
			return
		}
		var err error
		target, err = createCellularNetworkService(device)
		if err != nil {
			log.Printf("cellular DHCP repair: create network service on %s failed: %v", device, err)
			return
		}
		log.Printf("cellular DHCP repair: created network service %s on %s", target, device)
	}
	// A service whose en* device is gone cannot get a lease; renewing DHCP
	// would only burn 30 s. See handleMissingCellularInterface.
	if _, err := net.InterfaceByName(device); err != nil {
		a.handleMissingCellularInterface(target, device)
		return
	}
	if !a.ifaceMissingSince.IsZero() {
		log.Printf("cellular interface: %s is back after %s", device, time.Since(a.ifaceMissingSince).Round(time.Second))
	}
	a.ifaceMissingSince = time.Time{}
	a.ifaceMissingUnlockedSince = time.Time{}
	a.ifaceMissingReboots = 0
	if _, err := readMacIPv4ServiceInfo(target); err == nil {
		a.dhcpFailRounds.Store(0)
		return
	}
	log.Printf("cellular DHCP repair: %s has no IPv4 (%s)", target, describeMacInterface(device))
	const attempts = 2
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := renewMacNetworkServiceDHCP(target); err != nil {
			log.Printf("cellular DHCP repair: renew DHCP for %s failed: %v", target, err)
			return
		}
		info, waitErr := waitForMacIPv4Service(target, 15*time.Second)
		if waitErr == nil {
			log.Printf("cellular DHCP repair: %s -> %s", target, info.Address)
			a.dhcpFailRounds.Store(0)
			return
		}
		log.Printf("cellular DHCP repair: attempt %d/2: %v", attempt, waitErr)
	}
	// DHCP keeps failing: report the modem USB networking mode so a fresh
	// machine can be diagnosed (usbnet=0 means the adapter never comes up).
	dev := a.getUSBAT()
	if dev == nil {
		return
	}
	usbnetResp, err := dev.Command(`AT+QCFG="usbnet"`, 3*time.Second)
	if err != nil {
		return
	}
	log.Printf("cellular DHCP repair: AT+QCFG usbnet => %s", strings.TrimSpace(usbnetResp))
	a.maybeRebootForStuckDHCP(target, usbnetResp)
}

// Seen in the field: after a USB re-enumeration the module keeps its LTE
// bearer (CGPADDR has an IPv4 address, IPv6 RA still works) but its internal
// DHCP server for the ECM link stops answering. Renewing on the Mac side does
// not help; only a module reboot (AT+CFUN=1,1) brings the lease back.
const (
	stuckDHCPRoundsBeforeReboot = 2
	stuckDHCPRebootInterval     = 10 * time.Minute
)

// maybeRebootForStuckDHCP reboots the module when DHCP has failed for several
// rounds while the cellular side is healthy. It never reboots when usbnet is
// not ECM, when the modem has no IPv4 bearer, right after a fresh USB
// reconnect, or while the console lock screen is locked/unknown/recently
// unlocked (fail-closed).
func (a *app) maybeRebootForStuckDHCP(target, usbnetResp string) {
	dev := a.getUSBAT()
	if dev == nil {
		return
	}
	if age := a.usbATAge(); age > 0 && age < stuckDHCPPostReconnectGrace {
		log.Printf("cellular DHCP repair: USB AT reconnected %s ago (< %s grace); deferring stuck-DHCP escalation",
			age.Round(time.Second), stuckDHCPPostReconnectGrace)
		return
	}
	pdpResp, err := dev.Command("AT+CGPADDR=1", 3*time.Second)
	if err != nil {
		return
	}
	if !modemBearerReadyForDHCP(usbnetResp, pdpResp) {
		a.dhcpFailRounds.Store(0)
		return
	}
	rounds := int(a.dhcpFailRounds.Add(1))
	log.Printf("cellular DHCP repair: module bearer is up but DHCP failed %d/%d rounds", rounds, stuckDHCPRoundsBeforeReboot)
	if rounds < stuckDHCPRoundsBeforeReboot {
		return
	}
	// A reboot under the lock screen (or when lock state is unknown / just
	// unlocked) risks re-enumerating with a new random MAC while locked, which
	// macOS refuses to attach.
	canReboot, locked, known := a.canAutoRebootModule(time.Now(), missingIfaceGraceUnlocked)
	if !canReboot {
		log.Printf("cellular DHCP repair: deferring module reboot (locked=%t known=%t, require stable unlock >= %s)",
			locked, known, missingIfaceGraceUnlocked)
		return
	}
	// Final check right before rebooting in case the lease just arrived during
	// the AT round-trips (preventing killing a freshly recovered interface).
	if info, err := readMacIPv4ServiceInfo(target); err == nil {
		log.Printf("cellular DHCP repair: %s acquired %s right before reboot; aborting reboot", target, info.Address)
		a.dhcpFailRounds.Store(0)
		return
	}
	a.recoveryMu.Lock()
	defer a.recoveryMu.Unlock()
	dev = a.getUSBAT()
	if dev == nil || time.Since(a.lastModemReboot) < stuckDHCPRebootInterval {
		return
	}
	a.lastModemReboot = time.Now()
	a.dhcpFailRounds.Store(0)
	log.Printf("cellular DHCP repair: module DHCP server stuck; rebooting module (AT+CFUN=1,1)")
	_, _ = dev.Command("AT+CFUN=1,1", 3*time.Second)
	a.markUSBATDetached("cellular DHCP repair reboot")
}

// Seen in the field (2026-11-03): the module presents a new random ECM MAC on
// every boot. If it re-enumerates while the screen is locked, configd logs
// "Console locked, network interface[matching, unknown MAC] ignored" and never
// creates en11, not even after unlock. Only another re-enumeration with the
// screen unlocked brings it back. So: wait while locked, then reboot once.
const (
	missingIfaceGraceUnlocked = 20 * time.Second
	missingIfaceRebootGap     = 3 * time.Minute
	missingIfaceMaxReboots    = 2
)

func (a *app) handleMissingCellularInterface(service, device string) {
	now := time.Now()
	if a.ifaceMissingSince.IsZero() {
		a.ifaceMissingSince = now
	}
	locked, known, _ := a.updateConsoleLockState(now)
	lockState := "unlocked"
	if !known {
		lockState = "unknown"
	} else if locked {
		lockState = "locked"
	}
	missingFor := now.Sub(a.ifaceMissingSince).Round(time.Second)
	// Fail-closed: if screen is locked or lock state is unknown, wait.
	if locked || !known {
		a.ifaceMissingUnlockedSince = time.Time{}
		a.edgeLogger().LogError("iface_missing_locked", "cellular interface",
			fmt.Errorf("%s (service %s) missing, screen %s; macOS ignores new USB adapters while locked, waiting for unlock",
				device, service, lockState))
		return
	}
	a.edgeLogger().Clear("iface_missing_locked", "")
	if a.ifaceMissingUnlockedSince.IsZero() {
		a.ifaceMissingUnlockedSince = now
	}
	log.Printf("cellular interface: %s (service %s) missing for %s, screen %s", device, service, missingFor, lockState)
	// Give a normal re-enumeration (any recent reboot included) time to finish.
	if now.Sub(a.ifaceMissingUnlockedSince) < missingIfaceGraceUnlocked || now.Sub(a.lastModemReboot) < time.Minute {
		return
	}
	dev := a.getUSBAT()
	if dev == nil {
		return
	}
	usbnetResp, err := dev.Command(`AT+QCFG="usbnet"`, 3*time.Second)
	if err != nil {
		return
	}
	if !regexp.MustCompile(`"usbnet",\s*1\b`).MatchString(usbnetResp) {
		log.Printf("cellular interface: module usbnet is not ECM (%s); not rebooting", strings.TrimSpace(usbnetResp))
		return
	}
	if a.ifaceMissingReboots >= missingIfaceMaxReboots {
		if a.ifaceMissingReboots == missingIfaceMaxReboots {
			a.ifaceMissingReboots++
			log.Printf("cellular interface: still missing after %d module reboots; unplug and replug the module", missingIfaceMaxReboots)
		}
		return
	}
	a.recoveryMu.Lock()
	defer a.recoveryMu.Unlock()
	dev = a.getUSBAT()
	if dev == nil || time.Since(a.lastIfaceMissingReboot) < missingIfaceRebootGap {
		return
	}
	a.lastIfaceMissingReboot = now
	a.lastModemReboot = now
	a.ifaceMissingReboots++
	a.ifaceMissingUnlockedSince = time.Time{}
	log.Printf("cellular interface: rebooting module so macOS re-attaches %s with the screen unlocked (attempt %d/%d)", device, a.ifaceMissingReboots, missingIfaceMaxReboots)
	_, _ = dev.Command("AT+CFUN=1,1", 3*time.Second)
	a.markUSBATDetached("cellular interface missing reboot")
}

// cellularInterfaceNeedsAttention reports whether the cellular adapter is
// currently missing or has an in-progress stuck-DHCP recovery with the screen
// unlocked, so the recovery loop re-checks on the 8 s cadence instead of
// waiting a full 60 s between rounds.
func (a *app) cellularInterfaceNeedsAttention() bool {
	locked, known, _ := a.updateConsoleLockState(time.Now())
	if !known || locked {
		return false
	}
	return !a.ifaceMissingSince.IsZero() || a.dhcpFailRounds.Load() > 0
}

func describeMacInterface(device string) string {
	for _, item := range discoverMacNetworkInterfaces() {
		if item.Name == device {
			return fmt.Sprintf("status=%s ipv4=%q mac=%s", item.Status, item.IPv4, item.MAC)
		}
	}
	return "not in ifconfig"
}

// modemBearerReadyForDHCP reports whether the module is in ECM mode and holds
// a non-zero IPv4 address on PDP context 1, i.e. it should be serving DHCP.
func modemBearerReadyForDHCP(usbnetResp, pdpResp string) bool {
	if !regexp.MustCompile(`"usbnet",\s*1\b`).MatchString(usbnetResp) {
		return false
	}
	for _, addr := range parsePDPAddresses(pdpResp) {
		ip := net.ParseIP(addr)
		if ip != nil && ip.To4() != nil && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// findUnprovisionedUSBModemInterface returns the en* interface that macOS
// explicitly identifies as the DJI/Baiwang cellular adapter and has no network
// service yet. It avoids matching built-in Apple Ethernet Adapter (en3/en4)
// interfaces that also happen to use locally administered MAC addresses.
func findUnprovisionedUSBModemInterface(services []macNetworkService) string {
	return selectUnprovisionedDJIHardwarePort(discoverMacHardwarePorts(), services)
}

func selectUnprovisionedUSBInterface(interfaces []macNetInterface, services []macNetworkService) string {
	hasService := make(map[string]bool)
	for _, service := range services {
		hasService[service.Device] = true
	}
	for _, item := range interfaces {
		if item.Kind != "ethernet" || item.Name == "en0" || !isLocallyAdministeredMAC(item.MAC) {
			continue
		}
		if !hasService[item.Name] {
			return item.Name
		}
	}
	return ""
}

func isLocallyAdministeredMAC(mac string) bool {
	clean := strings.ReplaceAll(strings.TrimSpace(mac), "-", ":")
	parts := strings.Split(clean, ":")
	if len(parts) == 0 {
		return false
	}
	first, err := strconv.ParseUint(parts[0], 16, 8)
	if err != nil {
		return false
	}
	return first&0x02 != 0
}

func createCellularNetworkService(device string) (string, error) {
	for _, name := range []string{"Baiwang", "Baiwang 2", "DJI 4G"} {
		if err := createMacNetworkService(name, device); err != nil {
			continue
		}
		return name, nil
	}
	return "", fmt.Errorf("no available service name for %s", device)
}

func createMacNetworkService(name, device string) error {
	out, err := exec.Command("/usr/sbin/networksetup", "-createnetworkservice", name, device).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s on %s: %s", name, device, strings.TrimSpace(string(out)))
	}
	return nil
}

type macIPv4ServiceInfo struct {
	Address string
	Subnet  string
}

func parseMacIPv4ServiceInfo(output string) macIPv4ServiceInfo {
	var info macIPv4ServiceInfo
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch strings.TrimSpace(key) {
		case "IP address":
			info.Address = strings.TrimSpace(value)
		case "Subnet mask":
			info.Subnet = strings.TrimSpace(value)
		}
	}
	return info
}

func readMacIPv4ServiceInfo(name string) (macIPv4ServiceInfo, error) {
	out, err := exec.Command("/usr/sbin/networksetup", "-getinfo", name).CombinedOutput()
	if err != nil {
		return macIPv4ServiceInfo{}, fmt.Errorf("%s: %s", name, strings.TrimSpace(string(out)))
	}
	info := parseMacIPv4ServiceInfo(string(out))
	address := net.ParseIP(info.Address)
	if address == nil || address.IsUnspecified() || address.IsLinkLocalUnicast() || net.ParseIP(info.Subnet) == nil {
		return macIPv4ServiceInfo{}, fmt.Errorf("%s: 4G 网卡尚未取得有效 IPv4 地址", name)
	}
	return info, nil
}

func waitForMacIPv4Service(name string, timeout time.Duration) (macIPv4ServiceInfo, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		info, err := readMacIPv4ServiceInfo(name)
		if err == nil {
			return info, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return macIPv4ServiceInfo{}, lastErr
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func blockMacNetworkServiceRoute(name string, info macIPv4ServiceInfo) error {
	// Keep the USB ECM interface and its local address alive, but point its
	// router at itself. macOS therefore cannot use it as an internet fallback.
	// Restoring DHCP later returns the real QDC507 gateway without disabling
	// the network service, which avoids dropping the ECM carrier.
	out, err := exec.Command(
		"/usr/sbin/networksetup",
		"-setmanual",
		name,
		info.Address,
		info.Subnet,
		info.Address,
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *app) loadNetworkPolicyLocked() error {
	if a.networkPolicyLoaded {
		return nil
	}
	if a.networkPolicyPath == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		a.networkPolicyPath = filepath.Join(configDir, "DJOneHub", "network-policy.json")
	}
	var state cellularPolicyStatus
	data, err := os.ReadFile(a.networkPolicyPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		}
	}
	a.force4GOff = state.ForceOff
	a.disabled4GServices = append([]string(nil), state.Services...)
	a.networkPolicyLoaded = true
	return nil
}

func (a *app) persistNetworkPolicyLocked() error {
	if err := os.MkdirAll(filepath.Dir(a.networkPolicyPath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cellularPolicyStatus{
		ForceOff: a.force4GOff,
		Services: a.disabled4GServices,
	}, "", "  ")
	if err != nil {
		return err
	}
	temporary := a.networkPolicyPath + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, a.networkPolicyPath)
}

func appendUnique(items []string, value string) []string {
	for _, item := range items {
		if item == value {
			return items
		}
	}
	return append(items, value)
}

func (a *app) applyCellularPolicyLocked() error {
	services, err := discoverMacNetworkServices()
	if err != nil {
		return err
	}
	if a.force4GOff {
		// Keep the ECM carrier online for SMS/calls, but remove its usable internet
		// gateway. This is deliberately stronger than changing service priority:
		// an automatic fallback may still select 4G, but it cannot send traffic
		// through a route whose gateway is the interface itself.
		var skipped []string
		applied := 0
		for _, service := range services {
			if !isDJICellularService(service) || service.Disabled {
				continue
			}
			info, err := readMacIPv4ServiceInfo(service.Name)
			if err != nil {
				skipped = append(skipped, err.Error())
				continue
			}
			if err := blockMacNetworkServiceRoute(service.Name, info); err != nil {
				skipped = append(skipped, err.Error())
				continue
			}
			a.disabled4GServices = appendUnique(a.disabled4GServices, service.Name)
			applied++
		}
		if applied == 0 {
			if len(skipped) == 0 {
				return errors.New("未找到可用的 4G 网络服务")
			}
			return errors.New(strings.Join(skipped, "; "))
		}
		return a.persistNetworkPolicyLocked()
	}
	var restoreErrors []string
	for _, name := range a.disabled4GServices {
		if err := renewMacNetworkServiceDHCP(name); err != nil {
			log.Printf("restore DHCP for 4G network service %q: %v", name, err)
			restoreErrors = append(restoreErrors, err.Error())
		}
	}
	if len(restoreErrors) > 0 {
		if err := a.persistNetworkPolicyLocked(); err != nil {
			restoreErrors = append(restoreErrors, err.Error())
		}
		return errors.New(strings.Join(restoreErrors, "; "))
	}
	a.disabled4GServices = nil
	return a.persistNetworkPolicyLocked()
}

func (a *app) cellularPolicyStatus() (cellularPolicyStatus, error) {
	a.networkPolicyMu.Lock()
	defer a.networkPolicyMu.Unlock()
	if err := a.loadNetworkPolicyLocked(); err != nil {
		return cellularPolicyStatus{}, err
	}
	return cellularPolicyStatus{
		ForceOff: a.force4GOff,
		Services: append([]string(nil), a.disabled4GServices...),
	}, nil
}

func (a *app) getCellularPolicy(w http.ResponseWriter, _ *http.Request) {
	state, err := a.cellularPolicyStatus()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a *app) setCellularPolicy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ForceOff bool `json:"force_off"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	a.networkPolicyMu.Lock()
	defer a.networkPolicyMu.Unlock()
	if err := a.loadNetworkPolicyLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	previousForceOff := a.force4GOff
	previousServices := append([]string(nil), a.disabled4GServices...)
	a.force4GOff = body.ForceOff
	if err := a.applyCellularPolicyLocked(); err != nil {
		a.force4GOff = previousForceOff
		a.disabled4GServices = previousServices
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cellularPolicyStatus{
		ForceOff: a.force4GOff,
		Services: append([]string(nil), a.disabled4GServices...),
	})
}

func (a *app) startCellularPolicyGuard(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		a.networkPolicyMu.Lock()
		if err := a.loadNetworkPolicyLocked(); err != nil {
			log.Printf("load cellular policy: %v", err)
		} else if a.force4GOff {
			if err := a.applyCellularPolicyLocked(); err != nil {
				log.Printf("enforce cellular force-off policy: %v", err)
			}
		}
		a.networkPolicyMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) setUSBNetMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode int `json:"mode"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Mode < 0 || body.Mode > 3 {
		writeError(w, http.StatusBadRequest, "only usbnet mode 0, 1, 2 or 3 is allowed")
		return
	}
	command := fmt.Sprintf(`AT+QCFG="usbnet",%d`, body.Mode)
	response, err := a.runATCommand(command, 8*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":         body.Mode,
		"response":     response,
		"needs_reboot": true,
	})
}

func (a *app) rebootModule(w http.ResponseWriter, _ *http.Request) {
	log.Printf("module reboot requested via API (AT+CFUN=1,1)")
	response, err := a.runATCommand("AT+CFUN=1,1", 3*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.recoveryMu.Lock()
	a.lastModemReboot = time.Now()
	a.recoveryMu.Unlock()
	a.dhcpFailRounds.Store(0)
	a.markUSBATDetached("API module reboot")
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted": true,
		"response": response,
	})
}

func (a *app) readUSBProfile() (usbConfig, string, error) {
	response, err := a.runATCommand(`AT+QCFG="usbcfg"`, 8*time.Second)
	if err != nil {
		return usbConfig{}, "", err
	}
	config, err := parseUSBConfig(response)
	if err != nil {
		return usbConfig{}, "", err
	}
	return config, strings.TrimSpace(response), nil
}

func profileStatus(config usbConfig, raw string, needsReconnect bool, message string) usbProfileStatus {
	mode := "mac"
	if !config.uacEnabled() {
		mode = "mobile"
	}
	return usbProfileStatus{Mode: mode, UACEnabled: config.uacEnabled(), Configuration: raw, NeedsReconnect: needsReconnect, Message: message}
}

type usbProfileIntent struct {
	MobileArmed bool `json:"mobile_armed"`
}

func (a *app) loadUSBProfileIntentLocked() error {
	if a.usbProfileIntentLoaded {
		return nil
	}
	if a.usbProfileIntentPath == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		a.usbProfileIntentPath = filepath.Join(configDir, "DJOneHub", "usb-profile-intent.json")
	}
	var intent usbProfileIntent
	data, err := os.ReadFile(a.usbProfileIntentPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &intent); err != nil {
			return err
		}
	}
	a.usbProfileMobileArmed = intent.MobileArmed
	a.usbProfileIntentLoaded = true
	return nil
}

func (a *app) persistUSBProfileIntentLocked() error {
	if err := a.loadUSBProfileIntentLocked(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.usbProfileIntentPath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(usbProfileIntent{MobileArmed: a.usbProfileMobileArmed}, "", "  ")
	if err != nil {
		return err
	}
	temporary := a.usbProfileIntentPath + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, a.usbProfileIntentPath)
}

func (a *app) usbProfile(w http.ResponseWriter, _ *http.Request) {
	config, raw, err := a.readUSBProfile()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, profileStatus(config, raw, false, ""))
}

// setUSBProfile changes only Quectel's documented UAC field. Mobile mode saves
// the configuration without rebooting; unplugging to iPhone/iPad applies it.
func (a *app) setUSBProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode != "mobile" && mode != "mac" {
		writeError(w, http.StatusBadRequest, "mode must be mobile or mac")
		return
	}
	a.usbProfileMu.Lock()
	defer a.usbProfileMu.Unlock()
	// Keep standby protection on the module so iOS does not need a companion
	// app running in the background. Install while the Mac-side ADB function is
	// still available, before changing the persistent USB profile.
	if mode == "mobile" {
		if err := enableModuleNetworkWake(); err != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("启用模块网络唤醒失败: %v", err))
			return
		}
	} else if err := disableModuleNetworkWake(); err != nil {
		// Never block restoration of Mac mode. The helper also self-idles as soon
		// as USB Audio is present, even if ADB is temporarily unavailable here.
		log.Printf("disable module network wake: %v", err)
	}
	config, raw, err := a.readUSBProfile()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	wantUAC := mode == "mac"
	if config.uacEnabled() == wantUAC {
		a.usbProfileMobileArmed = mode == "mobile"
		if err := a.persistUSBProfileIntentLocked(); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("保存连接模式意图失败: %v", err))
			return
		}
		message := "当前已是 Mac 完整模式"
		if mode == "mobile" {
			message = "当前已是 iPhone/iPad 模式；拔插到移动设备后生效"
		}
		writeJSON(w, http.StatusOK, profileStatus(config, raw, false, message))
		return
	}
	if mode == "mobile" {
		if _, err := a.runATCommand("AT+QPCMV=0", 5*time.Second); err != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("关闭当前语音流失败: %v", err))
			return
		}
	}
	if _, err := a.runATCommand(config.withUAC(wantUAC), 8*time.Second); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("写入 USB 配置失败: %v", err))
		return
	}
	updated := usbConfig{fields: append(append([]string(nil), config.fields[:8]...), map[bool]string{true: "1", false: "0"}[wantUAC])}
	if mode == "mobile" {
		a.usbProfileMobileArmed = true
		if err := a.persistUSBProfileIntentLocked(); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("保存 iPhone/iPad 模式意图失败: %v", err))
			return
		}
		writeJSON(w, http.StatusAccepted, profileStatus(updated, raw, true, "已保存 iPhone/iPad 模式；现在直接拔出并连接移动设备即可"))
		return
	}
	a.usbProfileMobileArmed = false
	if err := a.persistUSBProfileIntentLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("保存 Mac 模式意图失败: %v", err))
		return
	}
	if _, err := a.runATCommand("AT+CFUN=1,1", 3*time.Second); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("已写入 Mac 模式，但模块重启失败: %v", err))
		return
	}
	writeJSON(w, http.StatusAccepted, profileStatus(updated, raw, true, "已恢复 Mac 完整模式，模块正在重新连接"))
}

func parseUSBNetMode(resp string) string {
	re := regexp.MustCompile(`\+QCFG:\s*"usbnet",(\d+)`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func parsePDPContexts(resp string) []pdpContext {
	re := regexp.MustCompile(`\+CGDCONT:\s*(\d+),"([^"]*)","([^"]*)"`)
	var contexts []pdpContext
	for _, match := range re.FindAllStringSubmatch(resp, -1) {
		id, _ := strconv.Atoi(match[1])
		contexts = append(contexts, pdpContext{ID: id, PDN: match[2], APN: match[3]})
	}
	return contexts
}

func parseActivePDPContexts(resp string) []int {
	re := regexp.MustCompile(`\+CGACT:\s*(\d+),1`)
	var contexts []int
	for _, match := range re.FindAllStringSubmatch(resp, -1) {
		id, _ := strconv.Atoi(match[1])
		contexts = append(contexts, id)
	}
	return contexts
}

func parsePDPAddresses(resp string) []string {
	re := regexp.MustCompile(`\+CGPADDR:\s*\d+,"([^"]*)"`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return nil
	}
	var out []string
	for _, part := range strings.Split(match[1], ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func discoverMacNetworkInterfaces() []macNetInterface {
	if interfaces, ok := discoverMacNetworkInterfacesNative(); ok {
		return interfaces
	}
	out, err := exec.Command("ifconfig").Output()
	if err != nil {
		return nil
	}
	return parseIfconfigInterfaces(string(out))
}

func parseIfconfigInterfaces(out string) []macNetInterface {
	var interfaces []macNetInterface
	for _, block := range splitIfconfigBlocks(out) {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		lines := strings.Split(block, "\n")
		if len(lines) == 0 {
			continue
		}
		fields := strings.Fields(lines[0])
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimSuffix(fields[0], ":")
		if name == "" || strings.HasPrefix(name, "lo") || strings.HasPrefix(name, "utun") {
			continue
		}
		item := macNetInterface{Name: name, Status: "unknown", Kind: classifyMacInterfaceName(name)}
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "status:") {
				item.Status = strings.TrimSpace(strings.TrimPrefix(line, "status:"))
			}
			if strings.HasPrefix(line, "ether ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					item.MAC = fields[1]
				}
			}
			if strings.HasPrefix(line, "inet ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					item.IPv4 = fields[1]
				}
			}
		}
		interfaces = append(interfaces, item)
	}
	return interfaces
}

func discoverMacDefaultRoute() macDefaultRoute {
	if route, ok := discoverMacDefaultRouteNative(); ok {
		return route
	}
	out, err := exec.Command("route", "-n", "get", "default").Output()
	if err != nil {
		return macDefaultRoute{}
	}
	return parseMacDefaultRoute(string(out))
}

func parseMacDefaultRoute(out string) macDefaultRoute {
	var route macDefaultRoute
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "gateway:") {
			route.Gateway = strings.TrimSpace(strings.TrimPrefix(line, "gateway:"))
		}
		if strings.HasPrefix(line, "interface:") {
			route.Interface = strings.TrimSpace(strings.TrimPrefix(line, "interface:"))
		}
	}
	return route
}

func splitIfconfigBlocks(out string) []string {
	var blocks []string
	var current []string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if line[0] != '\t' && line[0] != ' ' && strings.Contains(line, ":") {
			if len(current) > 0 {
				blocks = append(blocks, strings.Join(current, "\n"))
			}
			current = []string{line}
			continue
		}
		if len(current) > 0 {
			current = append(current, line)
		}
	}
	if len(current) > 0 {
		blocks = append(blocks, strings.Join(current, "\n"))
	}
	return blocks
}

func classifyMacInterfaceName(name string) string {
	switch {
	case strings.HasPrefix(name, "en"):
		return "ethernet"
	case strings.HasPrefix(name, "bridge"):
		return "bridge"
	case strings.HasPrefix(name, "awdl") || strings.HasPrefix(name, "llw") || strings.HasPrefix(name, "ap"):
		return "apple-wireless"
	default:
		return "other"
	}
}

func hasLikelyUSBNetworkInterface(interfaces []macNetInterface) bool {
	for _, item := range interfaces {
		if item.Kind == "ethernet" && item.Name != "en0" && item.Status == "active" {
			return true
		}
	}
	return false
}

func selectUSBTrafficInterface(interfaces []macNetInterface, route macDefaultRoute) string {
	for _, item := range interfaces {
		if item.Name == route.Interface && isUsableUSBTrafficInterface(item) {
			return item.Name
		}
	}
	for _, item := range interfaces {
		if isUsableUSBTrafficInterface(item) {
			return item.Name
		}
	}
	return ""
}

func isUsableUSBTrafficInterface(item macNetInterface) bool {
	if item.Kind != "ethernet" || item.Name == "en0" || item.Status != "active" {
		return false
	}
	address := net.ParseIP(item.IPv4)
	return address != nil && !address.IsUnspecified() && !address.IsLinkLocalUnicast()
}

func discoverMacInterfaceCounters() (map[string]networkByteCounters, error) {
	if counters, ok := discoverMacInterfaceCountersNative(); ok {
		return counters, nil
	}
	out, err := exec.Command("netstat", "-ibn").Output()
	if err != nil {
		return nil, err
	}
	return parseMacInterfaceCounters(string(out)), nil
}

func parseMacInterfaceCounters(out string) map[string]networkByteCounters {
	counters := make(map[string]networkByteCounters)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 || !strings.HasPrefix(fields[2], "<Link#") {
			continue
		}
		name := strings.TrimSuffix(fields[0], "*")
		rx, rxErr := strconv.ParseUint(fields[6], 10, 64)
		tx, txErr := strconv.ParseUint(fields[9], 10, 64)
		if name == "" || rxErr != nil || txErr != nil {
			continue
		}
		counters[name] = networkByteCounters{RX: rx, TX: tx}
	}
	return counters
}

func (a *app) loadProfileNotesLocked() error {
	if a.profileNotesLoaded {
		return nil
	}
	path := a.profileNotesPath
	if path == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("locate profile notes directory: %w", err)
		}
		path = filepath.Join(configDir, "DJOneHub", "profile-notes.json")
		a.profileNotesPath = path
	}
	notes := make(map[string]profileNote)
	readPath := path
	if _, err := os.Stat(readPath); errors.Is(err, os.ErrNotExist) {
		legacyPath := filepath.Join(filepath.Dir(filepath.Dir(path)), "VoHive macOS", "profile-notes.json")
		if _, legacyErr := os.Stat(legacyPath); legacyErr == nil {
			readPath = legacyPath
		}
	}
	data, err := os.ReadFile(readPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read profile notes: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &notes); err != nil {
			return fmt.Errorf("parse profile notes: %w", err)
		}
	}
	a.profileNotes = notes
	a.profileNotesLoaded = true
	return nil
}

func (a *app) persistProfileNotesLocked() error {
	if err := os.MkdirAll(filepath.Dir(a.profileNotesPath), 0o700); err != nil {
		return fmt.Errorf("create profile notes directory: %w", err)
	}
	data, err := json.MarshalIndent(a.profileNotes, "", "  ")
	if err != nil {
		return fmt.Errorf("encode profile notes: %w", err)
	}
	temporary := a.profileNotesPath + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return fmt.Errorf("write profile notes: %w", err)
	}
	if err := os.Rename(temporary, a.profileNotesPath); err != nil {
		return fmt.Errorf("replace profile notes: %w", err)
	}
	return nil
}

func (a *app) listESIMNotes(w http.ResponseWriter, _ *http.Request) {
	a.profileNotesMu.Lock()
	defer a.profileNotesMu.Unlock()
	if err := a.loadProfileNotesLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": a.profileNotes})
}

func (a *app) saveESIMNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ICCID string `json:"iccid"`
		Label string `json:"label"`
		Phone string `json:"phone"`
		Tags  string `json:"tags"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.ICCID = strings.TrimSpace(body.ICCID)
	body.Label = strings.TrimSpace(body.Label)
	body.Phone = strings.TrimSpace(body.Phone)
	body.Tags = strings.TrimSpace(body.Tags)
	if body.ICCID == "" {
		writeError(w, http.StatusBadRequest, "iccid is required")
		return
	}
	if len(body.Label) > 80 || len(body.Phone) > 80 || len(body.Tags) > 200 {
		writeError(w, http.StatusBadRequest, "本地备注字段过长")
		return
	}
	a.profileNotesMu.Lock()
	defer a.profileNotesMu.Unlock()
	if err := a.loadProfileNotesLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Label == "" && body.Phone == "" && body.Tags == "" {
		delete(a.profileNotes, body.ICCID)
	} else {
		a.profileNotes[body.ICCID] = profileNote{Label: body.Label, Phone: body.Phone, Tags: body.Tags}
	}
	if err := a.persistProfileNotesLocked(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "本地备注已保存", "note": a.profileNotes[body.ICCID]})
}

func atCommandSucceeded(response string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(response), "\r\n", "\n")
	return normalized == "OK" || strings.HasSuffix(normalized, "\nOK")
}

func (a *app) phonebookProbeCommand(command string, result *phonebookProbeResult) bool {
	response, err := a.runATCommand(command, 6*time.Second)
	if err != nil {
		result.Responses[command] = err.Error()
		return false
	}
	result.Responses[command] = strings.TrimSpace(response)
	return atCommandSucceeded(response)
}

// probeESIMPhonebook performs only AT test/read commands. It never writes a
// phonebook entry, so it is safe to use before enabling portable card notes.
func (a *app) probeESIMPhonebook(w http.ResponseWriter, _ *http.Request) {
	result := phonebookProbeResult{Responses: make(map[string]string)}
	if a.demo {
		result.StorageSupported = true
		result.StorageSelected = true
		result.ReadSupported = true
		result.WriteSupported = true
		result.StorageStatus = `+CPBS: "SM",0,250`
		result.Responses[`AT+CPBS=?`] = `+CPBS: ("SM","ME")\r\nOK`
		result.Responses[`AT+CPBR=?`] = `+CPBR: (1-250),40,14\r\nOK`
		result.Responses[`AT+CPBW=?`] = `+CPBW: (1-250),40,(129,145),16\r\nOK`
		writeJSON(w, http.StatusOK, result)
		return
	}

	if !a.phonebookProbeCommand(`AT+CPBS=?`, &result) {
		writeJSON(w, http.StatusOK, result)
		return
	}
	result.StorageSupported = strings.Contains(strings.ToUpper(result.Responses[`AT+CPBS=?`]), `"SM"`)
	if !result.StorageSupported {
		writeJSON(w, http.StatusOK, result)
		return
	}
	result.StorageSelected = a.phonebookProbeCommand(`AT+CPBS="SM"`, &result)
	if !result.StorageSelected {
		writeJSON(w, http.StatusOK, result)
		return
	}
	if a.phonebookProbeCommand(`AT+CPBS?`, &result) {
		result.StorageStatus = result.Responses[`AT+CPBS?`]
	}
	result.ReadSupported = a.phonebookProbeCommand(`AT+CPBR=?`, &result)
	result.WriteSupported = a.phonebookProbeCommand(`AT+CPBW=?`, &result)
	writeJSON(w, http.StatusOK, result)
}

const moduleNotePrefix = "VH1|"

func encodeModuleProfileNote(note moduleProfileNote) (string, error) {
	note.ICCID = strings.TrimSpace(note.ICCID)
	note.Label = strings.TrimSpace(note.Label)
	note.Phone = strings.TrimSpace(note.Phone)
	note.Tags = strings.TrimSpace(note.Tags)
	if note.ICCID == "" {
		return "", errors.New("iccid is required")
	}
	if len(note.Label) > 48 || len(note.Phone) > 40 || len(note.Tags) > 48 {
		return "", errors.New("模块资料名称、手机号或标签过长")
	}
	encode := func(value string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(value))
	}
	encoded := strings.Join([]string{moduleNotePrefix[:len(moduleNotePrefix)-1], note.ICCID, encode(note.Label), encode(note.Phone), encode(note.Tags)}, "|")
	if len(encoded) > 255 {
		return "", errors.New("模块通讯录记录超过容量")
	}
	return encoded, nil
}

func decodeModuleProfileNote(index int, text string) (moduleProfileNote, bool) {
	parts := strings.Split(text, "|")
	if len(parts) != 5 || parts[0] != strings.TrimSuffix(moduleNotePrefix, "|") || strings.TrimSpace(parts[1]) == "" {
		return moduleProfileNote{}, false
	}
	decode := func(value string) (string, bool) {
		data, err := base64.RawURLEncoding.DecodeString(value)
		return string(data), err == nil
	}
	label, labelOK := decode(parts[2])
	phone, phoneOK := decode(parts[3])
	tags, tagsOK := decode(parts[4])
	if !labelOK || !phoneOK || !tagsOK {
		return moduleProfileNote{}, false
	}
	return moduleProfileNote{Index: index, ICCID: parts[1], Label: label, Phone: phone, Tags: tags}, true
}

func (a *app) runATOK(command string, timeout time.Duration) (string, error) {
	response, err := a.runATCommand(command, timeout)
	if err != nil {
		return "", err
	}
	if !atCommandSucceeded(response) {
		return "", fmt.Errorf("%s: %s", command, strings.TrimSpace(response))
	}
	return response, nil
}

func parseMEPhonebookStatus(response string) (used, total int, err error) {
	re := regexp.MustCompile(`\+CPBS:\s*"ME",(\d+),(\d+)`)
	match := re.FindStringSubmatch(response)
	if len(match) != 3 {
		return 0, 0, errors.New("ME 通讯录容量未返回")
	}
	used, err = strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, err
	}
	total, err = strconv.Atoi(match[2])
	return used, total, err
}

func parseMEPhonebookEntries(response string) []modulePhonebookEntry {
	re := regexp.MustCompile(`(?m)\+CPBR:\s*(\d+),"([^"]*)",\d+,"([^"]*)"`)
	entries := make([]modulePhonebookEntry, 0)
	for _, match := range re.FindAllStringSubmatch(response, -1) {
		index, err := strconv.Atoi(match[1])
		if err == nil {
			entries = append(entries, modulePhonebookEntry{Index: index, Number: match[2], Text: match[3]})
		}
	}
	return entries
}

func (a *app) readModuleESIMNotes() (map[string]moduleProfileNote, map[int]bool, int, int, error) {
	if _, err := a.runATOK(`AT+CPBS="ME"`, 6*time.Second); err != nil {
		return nil, nil, 0, 0, err
	}
	status, err := a.runATOK(`AT+CPBS?`, 6*time.Second)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	used, total, err := parseMEPhonebookStatus(status)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	notes := make(map[string]moduleProfileNote)
	occupied := make(map[int]bool)
	if used == 0 {
		return notes, occupied, used, total, nil
	}
	response, err := a.runATOK(fmt.Sprintf("AT+CPBR=1,%d", total), 20*time.Second)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	for _, entry := range parseMEPhonebookEntries(response) {
		occupied[entry.Index] = true
		if note, ok := decodeModuleProfileNote(entry.Index, entry.Text); ok {
			notes[note.ICCID] = note
		}
	}
	return notes, occupied, used, total, nil
}

func (a *app) listModuleESIMNotes(w http.ResponseWriter, _ *http.Request) {
	a.moduleNotesMu.Lock()
	defer a.moduleNotesMu.Unlock()
	notes, _, used, total, err := a.readModuleESIMNotes()
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("读取模块资料库失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": notes, "used": used, "total": total})
}

func (a *app) saveModuleESIMNote(w http.ResponseWriter, r *http.Request) {
	var body moduleProfileNote
	if !decodeJSON(w, r, &body) {
		return
	}
	a.moduleNotesMu.Lock()
	defer a.moduleNotesMu.Unlock()
	notes, occupied, _, total, err := a.readModuleESIMNotes()
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("读取模块资料库失败: %v", err))
		return
	}
	current, exists := notes[strings.TrimSpace(body.ICCID)]
	if strings.TrimSpace(body.Label) == "" && strings.TrimSpace(body.Phone) == "" && strings.TrimSpace(body.Tags) == "" {
		if !exists {
			writeJSON(w, http.StatusOK, map[string]string{"message": "模块资料库中没有此记录"})
			return
		}
		if _, err := a.runATOK(fmt.Sprintf("AT+CPBW=%d", current.Index), 8*time.Second); err != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("删除模块资料失败: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"message": "模块资料已删除"})
		return
	}
	encoded, err := encodeModuleProfileNote(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	index := current.Index
	if !exists {
		for candidate := 1; candidate <= total; candidate++ {
			if !occupied[candidate] {
				index = candidate
				break
			}
		}
	}
	if index == 0 {
		writeError(w, http.StatusConflict, "模块通讯录已满")
		return
	}
	command := fmt.Sprintf(`AT+CPBW=%d,"00000000000",129,"%s"`, index, encoded)
	if _, err := a.runATOK(command, 8*time.Second); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("写入模块资料失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "模块资料已保存", "index": index})
}

func (a *app) esimOverview(w http.ResponseWriter, _ *http.Request) {
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]any{
			"chip_info": map[string]any{
				"sku_name":      "eUICC Demo Card",
				"serial_number": "DEMO-001",
				"firmware":      "1.0.0",
				"eids": []map[string]any{{
					"aid": "A0000005591010FFFFFFFF8900000100",
					"eid": "89049032000000000000000000000001",
				}},
			},
			"profiles": []map[string]any{{
				"eid":     "89049032000000000000000000000001",
				"aid_hex": "A0000005591010FFFFFFFF8900000100",
				"profiles": []map[string]any{
					{
						"iccid": "89860123456789012345", "name": "中国移动",
						"service_provider_name": "China Mobile", "state": 1, "state_text": "enabled",
					},
					{
						"iccid": "8944100000000000001", "name": "英国旅行卡",
						"service_provider_name": "giffgaff UK", "state": 0, "state_text": "disabled",
					},
					{
						"iccid": "8949020000000000002", "name": "欧洲数据卡",
						"service_provider_name": "Travel Europe", "state": 0, "state_text": "disabled",
					},
				},
			}},
		})
		return
	}
	esimManager, _ := a.currentESIMManager()
	if esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	overview, err := esimManager.GetEsimOverview()
	if err != nil {
		if isPhysicalSIMESIMProbeError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"card_type": "physical_sim",
				"message":   "当前卡片为实体卡，非 eSIM 卡片",
			})
			return
		}
		log.Printf("eSIM overview failed: %v", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

// A normal physical SIM cannot open the GSMA eUICC management AIDs. The
// manager reports that as no eUICC discovered with an AT+CCHO ERROR; expose it
// as a neutral card type instead of leaking an implementation error to the UI.
func isPhysicalSIMESIMProbeError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "未发现任何 euicc") &&
		strings.Contains(message, "at+ccho") &&
		strings.Contains(message, "error")
}

func (a *app) esimHealth(w http.ResponseWriter, _ *http.Request) {
	esimManager, _ := a.currentESIMManager()
	if esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	overview, err := esimManager.GetEsimOverview()
	if err != nil {
		if isPhysicalSIMESIMProbeError(err) {
			writeJSON(w, http.StatusOK, map[string]any{"card_type": "physical_sim"})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	var active *esim.ProfileItem
	for _, group := range overview.Profiles {
		for index := range group.Profiles {
			if group.Profiles[index].State == 1 {
				active = &group.Profiles[index]
				break
			}
		}
		if active != nil {
			break
		}
	}
	if active == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "eSIM 卡片已识别，但没有已启用的 Profile"})
		return
	}

	if err := a.ensureUSBAT(); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	status, err := a.usbATStatus()
	if err != nil {
		a.resetUSBATIfGone(err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	registered := status.RegStatus == 1 || status.RegStatus == 5
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             status.SimInserted && registered,
		"active_profile": active,
		"module_iccid":   status.ICCID,
		"imsi":           status.IMSI,
		"operator":       status.Operator,
		"registration":   status.RegStatusText,
		"registered":     registered,
		"signal_dbm":     status.SignalDBM,
		"network_mode":   status.NetworkMode,
	})
}

func (a *app) switchESIM(w http.ResponseWriter, r *http.Request) {
	esimManager, switchAllowed := a.currentESIMManager()
	if !a.demo && esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	var body struct {
		ICCID string `json:"iccid"`
		AID   string `json:"aid"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.ICCID) == "" {
		writeError(w, http.StatusBadRequest, "iccid is required")
		return
	}
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]any{
			"switch_accepted": true,
			"phase":           "done",
			"target_iccid":    body.ICCID,
		})
		return
	}
	if !switchAllowed && a.modem == nil {
		writeError(w, http.StatusServiceUnavailable, "USB AT eSIM/卡片当前暂不允许切换 Profile")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	result, err := esimManager.SwitchProfileWithResult(ctx, body.ICCID, body.AID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	// Enabling a Profile resets the eUICC, but the DJI modem can keep the
	// previous SIM session (and therefore its CNUM) until its own firmware is
	// restarted.  Reload it here so the newly enabled Profile actually becomes
	// the modem's active subscriber identity.
	rebootResponse, rebootErr := a.runATCommand("AT+CFUN=1,1", 3*time.Second)
	rebootRequested := rebootErr == nil
	rebootWarning := ""
	if rebootErr != nil {
		// A USB disconnect immediately after CFUN is expected on some firmware;
		// the command may already have been accepted before the bridge drops.
		upper := strings.ToUpper(rebootErr.Error())
		if strings.Contains(upper, "NO_DEVICE") || strings.Contains(upper, "NOT_FOUND") {
			rebootRequested = true
		} else {
			rebootWarning = rebootErr.Error()
			log.Printf("eSIM profile switched but module restart was not confirmed: %v", rebootErr)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"switch_accepted":         result.SwitchAccepted,
		"phase":                   result.Phase,
		"target_iccid":            result.TargetICCID,
		"recovery_pending":        result.RecoveryPending,
		"module_reboot_requested": rebootRequested,
		"module_reboot_response":  rebootResponse,
		"module_reboot_warning":   rebootWarning,
		"reconnect_wait_seconds":  10,
	})
}

func (a *app) renameESIMProfile(w http.ResponseWriter, r *http.Request) {
	esimManager, _ := a.currentESIMManager()
	if !a.demo && esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	var body struct {
		ICCID string `json:"iccid"`
		AID   string `json:"aid"`
		Name  string `json:"name"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.ICCID = strings.TrimSpace(body.ICCID)
	body.Name = strings.TrimSpace(body.Name)
	if body.ICCID == "" || body.Name == "" {
		writeError(w, http.StatusBadRequest, "iccid and name are required")
		return
	}
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]string{"message": "Profile 名称修改成功"})
		return
	}
	if err := esimManager.RenameProfile(body.ICCID, body.Name, body.AID); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("修改 Profile 名称失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "Profile 名称修改成功"})
}

func (a *app) deleteESIMProfile(w http.ResponseWriter, r *http.Request) {
	esimManager, _ := a.currentESIMManager()
	if !a.demo && esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	var body struct {
		ICCID string `json:"iccid"`
		AID   string `json:"aid"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.ICCID = strings.TrimSpace(body.ICCID)
	if body.ICCID == "" {
		writeError(w, http.StatusBadRequest, "iccid is required")
		return
	}
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]string{"message": "Profile 已删除"})
		return
	}
	result, err := esimManager.DeleteProfile(body.ICCID, body.AID)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("删除 Profile 失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) downloadESIMProfile(w http.ResponseWriter, r *http.Request) {
	esimManager, _ := a.currentESIMManager()
	if !a.demo && esimManager == nil {
		writeError(w, http.StatusServiceUnavailable, "eSIM manager is unavailable")
		return
	}
	var body struct {
		SMDP             string `json:"smdp"`
		MatchingID       string `json:"matching_id"`
		ConfirmationCode string `json:"confirmation_code"`
		AID              string `json:"aid"`
		IMEI             string `json:"imei"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.SMDP = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(body.SMDP, "https://"), "http://"))
	if body.SMDP == "" {
		writeError(w, http.StatusBadRequest, "smdp is required")
		return
	}
	if strings.TrimSpace(body.IMEI) == "" {
		writeError(w, http.StatusBadRequest, "imei is required for USB AT eSIM download")
		return
	}
	if a.demo {
		writeJSON(w, http.StatusOK, map[string]string{"message": "演示：Profile 下载完成"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	result, err := esimManager.DownloadProfile(ctx, body.AID, body.SMDP, body.MatchingID, body.ConfirmationCode, body.IMEI, func(event esim.DownloadProgressEvent) {
		log.Printf("eSIM download %d%% %s", event.Pct, event.Msg)
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("下载 Profile 失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
