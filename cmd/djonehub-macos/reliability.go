package main

import (
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// Give a freshly reconnected module a brief grace window to finish initial
	// link bring-up before counting DHCP failures. Healthy plugs obtain a lease
	// in 6–10 s and each ensureCellularDHCP round already waits 30 s, so 15 s
	// avoids killing a just-reconnected adapter without delaying genuine stuck-
	// DHCP recovery by minutes.
	stuckDHCPPostReconnectGrace = 15 * time.Second

	// Consecutive AT command timeouts before tearing down a still-present USB
	// AT bridge (prevents a single cold-boot slow command from triggering a
	// spurious detach/reopen cycle).
	usbATTimeoutsBeforeDetach = 2

	// Signal recovery escalation limits.
	signalRecoveryMaxReboots     = 2
	signalRecoveryFirstBackoff   = 10 * time.Minute
	signalRecoverySecondBackoff  = 30 * time.Minute
	signalRecoveryRadioCycleGap  = 15 * time.Minute
	signalRecoveryMinUnlockGrace = 20 * time.Second
)

type usbATErrorAction int

const (
	usbATActionIgnore usbATErrorAction = iota
	usbATActionCountTimeout
	usbATActionDetach
)

// classifyUSBATError decides whether an AT transport error means the device is
// physically gone (detach immediately) or timed out (require consecutive
// timeouts before detaching so a single cold-boot slow response does not reset
// usbATOpenedAt and delay DHCP recovery).
func classifyUSBATError(err error, prevTimeouts int, devicePresent bool) (usbATErrorAction, int) {
	if err == nil {
		return usbATActionIgnore, 0
	}
	text := strings.ToUpper(err.Error())
	if strings.Contains(text, "NO_DEVICE") || strings.Contains(text, "NOT_FOUND") {
		return usbATActionDetach, 0
	}
	if strings.Contains(text, "USB AT COMMAND TIMED OUT") {
		next := prevTimeouts + 1
		if !devicePresent || next >= usbATTimeoutsBeforeDetach {
			return usbATActionDetach, next
		}
		return usbATActionCountTimeout, next
	}
	return usbATActionIgnore, prevTimeouts
}

type usbStaticStatus struct {
	IMEI     string
	Firmware string
	ICCID    string
	IMSI     string
	APN      string
}

type signalRecoveryStep int

const (
	signalStepNone signalRecoveryStep = iota
	signalStepAttach
	signalStepRadioCycle
	signalStepModuleReboot
)

type signalRecoveryInput struct {
	LostCount           int
	RegStatus           int
	SimReady            bool
	CanAutoReboot       bool
	RebootsInEpisode    int
	SinceLastReboot     time.Duration
	SinceLastRadioCycle time.Duration
}

// decideSignalRecovery selects the next cellular recovery action while
// preventing reboot storms when no SIM is present, the modem is still
// searching, or the macOS console is locked/unknown (fail-closed).
func decideSignalRecovery(in signalRecoveryInput) signalRecoveryStep {
	if !in.SimReady || in.LostCount <= 0 {
		return signalStepNone
	}
	attachAt := 3
	radioCycleAt := 6
	rebootAt := 15
	if in.RegStatus == 2 {
		// Registration status 2 means "searching for operator". Give the modem
		// much longer before resetting the radio or rebooting.
		attachAt = 4
		radioCycleAt = 12
		rebootAt = 24
	}
	switch {
	case in.LostCount == attachAt:
		return signalStepAttach
	case in.LostCount == radioCycleAt:
		return signalStepRadioCycle
	case in.LostCount >= rebootAt:
		if !in.CanAutoReboot {
			// Never trigger a USB re-enumeration while the screen is locked or
			// lock state is unknown; periodically cycle the radio in-place instead.
			if in.SinceLastRadioCycle >= signalRecoveryRadioCycleGap {
				return signalStepRadioCycle
			}
			return signalStepNone
		}
		if in.RebootsInEpisode >= signalRecoveryMaxReboots {
			return signalStepNone
		}
		backoff := signalRecoveryFirstBackoff
		if in.RebootsInEpisode > 0 {
			backoff = signalRecoverySecondBackoff
		}
		if in.SinceLastReboot < backoff {
			return signalStepNone
		}
		return signalStepModuleReboot
	default:
		return signalStepNone
	}
}

// canAutoRebootForLockState enforces fail-closed lock-screen gating: automatic
// module reboots (AT+CFUN=1,1) are only allowed when the GUI session is known
// to be unlocked and has stayed unlocked for at least grace.
func canAutoRebootForLockState(locked, known bool, unlockedSince, now time.Time, grace time.Duration) bool {
	if locked || !known {
		return false
	}
	if unlockedSince.IsZero() {
		return false
	}
	return now.Sub(unlockedSince) >= grace
}

type macHardwarePort struct {
	Name   string
	Device string
	MAC    string
}

func discoverMacHardwarePorts() []macHardwarePort {
	if ports, ok := discoverMacHardwarePortsNative(); ok {
		return ports
	}
	out, err := exec.Command("/usr/sbin/networksetup", "-listallhardwareports").Output()
	if err != nil {
		return nil
	}
	return parseMacHardwarePorts(string(out))
}

func parseMacHardwarePorts(output string) []macHardwarePort {
	var ports []macHardwarePort
	var current *macHardwarePort
	for _, raw := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			if current != nil && current.Device != "" {
				ports = append(ports, *current)
			}
			current = nil
			continue
		}
		if strings.HasPrefix(line, "Hardware Port:") {
			if current != nil && current.Device != "" {
				ports = append(ports, *current)
			}
			current = &macHardwarePort{
				Name: strings.TrimSpace(strings.TrimPrefix(line, "Hardware Port:")),
			}
			continue
		}
		if current == nil {
			continue
		}
		if strings.HasPrefix(line, "Device:") {
			current.Device = strings.TrimSpace(strings.TrimPrefix(line, "Device:"))
		} else if strings.HasPrefix(line, "Ethernet Address:") {
			current.MAC = strings.TrimSpace(strings.TrimPrefix(line, "Ethernet Address:"))
		}
	}
	if current != nil && current.Device != "" {
		ports = append(ports, *current)
	}
	return ports
}

func isDJICellularHardwarePort(port macHardwarePort) bool {
	name := strings.ToLower(strings.TrimSpace(port.Name))
	if !regexp.MustCompile(`^en\d+$`).MatchString(port.Device) {
		return false
	}
	return strings.Contains(name, "baiwang") ||
		strings.Contains(name, "quectel") ||
		strings.Contains(name, "dji")
}

// selectUnprovisionedDJIHardwarePort finds an en* device that macOS explicitly
// identifies as the DJI/Baiwang cellular adapter and has no network service yet.
func selectUnprovisionedDJIHardwarePort(ports []macHardwarePort, services []macNetworkService) string {
	hasService := make(map[string]bool, len(services))
	for _, s := range services {
		hasService[s.Device] = true
	}
	for _, p := range ports {
		if !isDJICellularHardwarePort(p) {
			continue
		}
		if !hasService[p.Device] {
			return p.Device
		}
	}
	return ""
}

// djiCellularDevices returns the set of en* BSD device names belonging to the
// DJI/Baiwang 4G module according to macOS network services and hardware ports.
func djiCellularDevices(services []macNetworkService, ports []macHardwarePort) map[string]bool {
	out := make(map[string]bool)
	for _, s := range services {
		if isDJICellularService(s) {
			out[s.Device] = true
		}
	}
	for _, p := range ports {
		if isDJICellularHardwarePort(p) {
			out[p.Device] = true
		}
	}
	return out
}

func parseUSBATPSAttached(resp string) bool {
	re := regexp.MustCompile(`\+CGATT:\s*(\d+)`)
	match := re.FindStringSubmatch(resp)
	return len(match) == 2 && match[1] == "1"
}

func parseUSBATIMEI(resp string) string {
	for _, line := range splitATLines(resp) {
		up := strings.ToUpper(line)
		if up == "OK" || strings.HasPrefix(up, "AT") {
			continue
		}
		if len(line) >= 14 && len(line) <= 17 {
			if _, err := strconv.ParseUint(line, 10, 64); err == nil {
				return line
			}
		}
	}
	return ""
}

func parseUSBATAPN(resp string) string {
	re := regexp.MustCompile(`\+CGDCONT:\s*1,"[^"]*","([^"]*)"`)
	match := re.FindStringSubmatch(resp)
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

func (a *app) edgeLogger() *edgeLogger {
	a.edgeLogOnce.Do(func() {
		a.edgeLog = newEdgeLogger(10 * time.Minute)
	})
	return a.edgeLog
}

func (a *app) getUSBAT() *usbAT {
	a.usbATMu.RLock()
	defer a.usbATMu.RUnlock()
	return a.usbAT
}

func (a *app) usbATAge() time.Duration {
	a.usbATMu.RLock()
	openedAt := a.usbATOpenedAt
	a.usbATMu.RUnlock()
	if openedAt.IsZero() {
		return 0
	}
	return time.Since(openedAt)
}

func (a *app) updateConsoleLockState(now time.Time) (locked bool, known bool, unlockedSince time.Time) {
	locked, known = consoleLocked()
	a.lockStateMu.Lock()
	defer a.lockStateMu.Unlock()
	if !a.lockStateInitialized || a.lastConsoleLocked != locked || a.lastConsoleKnown != known {
		if a.lockStateInitialized {
			log.Printf("console lock state: locked=%t known=%t", locked, known)
		}
		a.lockStateInitialized = true
		a.lastConsoleLocked = locked
		a.lastConsoleKnown = known
		if !locked && known {
			a.consoleUnlockedSince = now
		} else {
			a.consoleUnlockedSince = time.Time{}
		}
	} else if !locked && known && a.consoleUnlockedSince.IsZero() {
		a.consoleUnlockedSince = now
	}
	return locked, known, a.consoleUnlockedSince
}

func (a *app) canAutoRebootModule(now time.Time, grace time.Duration) (bool, bool, bool) {
	locked, known, unlockedSince := a.updateConsoleLockState(now)
	return canAutoRebootForLockState(locked, known, unlockedSince, now, grace), locked, known
}

// systemWake handles soft wake notifications from the macOS menu-bar app so
// sleep/wake refreshes USB AT, DHCP, and proxy TUN state without killing the
// daemon process and wiping in-memory state.
func (a *app) systemWake(w http.ResponseWriter, _ *http.Request) {
	if !a.demo {
		go a.handleSystemWake()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted": true,
	})
}

func (a *app) handleSystemWake() {
	log.Printf("system wake reported; refreshing USB AT, DHCP, and proxy guard")
	a.recoveryMu.Lock()
	a.signalRecoveryReboots = 0
	a.recoveryMu.Unlock()

	if dev := a.getUSBAT(); dev != nil {
		if a.currentUSBDevice() == nil {
			a.markUSBATDetached("system wake detected disconnected module")
		} else if _, err := dev.Command("AT", 2*time.Second); err != nil {
			a.markUSBATDetached("system wake AT probe failed: " + err.Error())
		}
	}
	if a.getUSBAT() == nil {
		a.usbATMu.Lock()
		a.usbATBackoffUntil = time.Time{}
		a.usbATBackoffErr = ""
		a.usbATMu.Unlock()
		_ = a.ensureUSBAT()
	}
	go a.ensureCellularDHCPNonBlocking()
	if a.proxyGuard != nil {
		a.proxyGuard.triggerWakeCheck()
	}
}
