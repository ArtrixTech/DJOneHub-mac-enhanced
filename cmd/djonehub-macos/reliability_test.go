package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCanAutoRebootForLockStateFailClosed(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	grace := 20 * time.Second

	cases := []struct {
		name          string
		locked        bool
		known         bool
		unlockedSince time.Time
		want          bool
	}{
		{"locked blocks reboot", true, true, now.Add(-time.Hour), false},
		{"unknown lock state fail-closed", false, false, now.Add(-time.Hour), false},
		{"zero unlocked timestamp blocks reboot", false, true, time.Time{}, false},
		{"recently unlocked below grace blocks reboot", false, true, now.Add(-19 * time.Second), false},
		{"stable unlock at grace allows reboot", false, true, now.Add(-20 * time.Second), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canAutoRebootForLockState(tc.locked, tc.known, tc.unlockedSince, now, grace); got != tc.want {
				t.Fatalf("canAutoRebootForLockState() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDecideSignalRecoveryGuards(t *testing.T) {
	// No SIM must never escalate.
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 30, RegStatus: 0, SimReady: false, CanAutoReboot: true,
		SinceLastReboot: time.Hour, SinceLastRadioCycle: time.Hour,
	}); step != signalStepNone {
		t.Fatalf("no SIM returned %v, want none", step)
	}

	// Searching (reg=2) must not trigger radio cycle at 6 or reboot at 15.
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 6, RegStatus: 2, SimReady: true, CanAutoReboot: true,
		SinceLastReboot: time.Hour, SinceLastRadioCycle: time.Hour,
	}); step != signalStepNone {
		t.Fatalf("reg=2 at lost=6 returned %v, want none", step)
	}
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 12, RegStatus: 2, SimReady: true, CanAutoReboot: true,
		SinceLastReboot: time.Hour, SinceLastRadioCycle: time.Hour,
	}); step != signalStepRadioCycle {
		t.Fatalf("reg=2 at lost=12 returned %v, want radioCycle", step)
	}

	// Locked console must never allow AT+CFUN=1,1 reboot; cycles radio only after gap.
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 30, RegStatus: 2, SimReady: true, CanAutoReboot: false,
		SinceLastReboot: time.Hour, SinceLastRadioCycle: 5 * time.Minute,
	}); step != signalStepNone {
		t.Fatalf("locked within radio cycle gap returned %v, want none", step)
	}
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 30, RegStatus: 2, SimReady: true, CanAutoReboot: false,
		SinceLastReboot: time.Hour, SinceLastRadioCycle: 20 * time.Minute,
	}); step != signalStepRadioCycle {
		t.Fatalf("locked past radio cycle gap returned %v, want radioCycle (not reboot)", step)
	}

	// Unlocked with exponential backoff and cap of 2 reboots per episode.
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 24, RegStatus: 2, SimReady: true, CanAutoReboot: true,
		RebootsInEpisode: 0, SinceLastReboot: 10 * time.Minute, SinceLastRadioCycle: time.Hour,
	}); step != signalStepModuleReboot {
		t.Fatalf("first unlocked reboot returned %v, want moduleReboot", step)
	}
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 40, RegStatus: 2, SimReady: true, CanAutoReboot: true,
		RebootsInEpisode: 1, SinceLastReboot: 20 * time.Minute, SinceLastRadioCycle: time.Hour,
	}); step != signalStepNone {
		t.Fatalf("second reboot before 30m backoff returned %v, want none", step)
	}
	if step := decideSignalRecovery(signalRecoveryInput{
		LostCount: 60, RegStatus: 2, SimReady: true, CanAutoReboot: true,
		RebootsInEpisode: 2, SinceLastReboot: 2 * time.Hour, SinceLastRadioCycle: time.Hour,
	}); step != signalStepNone {
		t.Fatalf("reboot beyond max episode cap returned %v, want none", step)
	}
}

func TestIsPhysicalEgressInterface(t *testing.T) {
	cases := []struct {
		iface string
		want  bool
	}{
		{"en0", true},
		{"en11", true},
		{"en6", true},
		{"feth3674", false},
		{"utun2333", false},
		{"bridge0", false},
		{"awdl0", false},
		{"llw0", false},
		{"lo0", false},
		{"anpi0", false},
		{"ap1", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isPhysicalEgressInterface(tc.iface); got != tc.want {
			t.Fatalf("isPhysicalEgressInterface(%q) = %v, want %v", tc.iface, got, tc.want)
		}
	}
}

func TestParseMacHardwarePortsAndCellularSelection(t *testing.T) {
	sample := `
Hardware Port: Ethernet Adapter (en3)
Device: en3
Ethernet Address: 8a:ea:d4:3d:68:64

Hardware Port: Baiwang
Device: en11
Ethernet Address: 2e:1a:c8:c9:7b:ba

Hardware Port: AX88179A
Device: en6
Ethernet Address: 00:e0:4c:68:01:02

Hardware Port: Wi-Fi
Device: en0
Ethernet Address: 68:5e:dd:07:a4:3c
`
	ports := parseMacHardwarePorts(sample)
	if len(ports) != 4 {
		t.Fatalf("parsed %d ports, want 4", len(ports))
	}
	// Built-in Apple en3 has a locally administered MAC (8a) and no service;
	// must NOT be selected as DJI cellular. Only Baiwang en11 should match.
	services := []macNetworkService{
		{Name: "Wi-Fi", HardwarePort: "Wi-Fi", Device: "en0"},
	}
	if got := selectUnprovisionedDJIHardwarePort(ports, services); got != "en11" {
		t.Fatalf("selectUnprovisionedDJIHardwarePort = %q, want en11", got)
	}
	devs := djiCellularDevices(services, ports)
	if !devs["en11"] || devs["en6"] || devs["en3"] || devs["en0"] {
		t.Fatalf("unexpected djiCellularDevices map: %+v", devs)
	}
}

func TestSMSCacheAtomicPersistenceAndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sms-cache.json")
	ts := time.Date(2026, 11, 29, 14, 55, 27, 0, time.UTC)

	a := &app{smsStorePath: path}
	newCount, total, err := a.mergeSMSPersist([]receivedSMS{
		{Sender: "10010", Content: "验证码 123456", Timestamp: ts},
	})
	if err != nil {
		t.Fatalf("mergeSMSPersist failed: %v", err)
	}
	if newCount != 1 || total != 1 {
		t.Fatalf("got new=%d total=%d, want 1/1", newCount, total)
	}

	restarted := &app{smsStorePath: path}
	restarted.loadSMSCache()
	if len(restarted.sms) != 1 || restarted.sms[0].Code != "123456" {
		t.Fatalf("reloaded sms = %+v", restarted.sms)
	}

	restarted.clearSMSCache()
	reloadedAfterClear := &app{smsStorePath: path}
	reloadedAfterClear.loadSMSCache()
	if len(reloadedAfterClear.sms) != 0 {
		t.Fatalf("expected 0 messages after clear, got %d", len(reloadedAfterClear.sms))
	}
}

func TestProxyGuardPersistsTunOffAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "proxy-guard.json")
	ctrl := proxyController{Source: "test", HTTP: "127.0.0.1:9090"}

	g1 := &proxyGuard{settingsPath: settingsPath}
	g1.markTunOff(ctrl)

	g2 := &proxyGuard{settingsPath: settingsPath}
	g2.mu.Lock()
	if err := g2.loadLocked(); err != nil {
		g2.mu.Unlock()
		t.Fatalf("loadLocked failed: %v", err)
	}
	_, exists := g2.tunOffByGuard[ctrl.key()]
	g2.mu.Unlock()
	if !exists {
		t.Fatalf("expected tunOffByGuard to survive restart")
	}

	g2.clearTunOff(ctrl)
	if _, err := os.Stat(filepath.Join(dir, "proxy-guard-state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected state file removed once empty, err=%v", err)
	}
}

func TestRotatingFileWriterRotates(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "djonehub.log")
	w, err := newRotatingFileWriter(logPath, 64, 2)
	if err != nil {
		t.Fatalf("newRotatingFileWriter: %v", err)
	}
	defer w.Close()

	line := strings.Repeat("x", 40) + "\n"
	for i := 0; i < 6; i++ {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected .1 backup to exist: %v", err)
	}
	if _, err := os.Stat(logPath + ".2"); err != nil {
		t.Fatalf("expected .2 backup to exist: %v", err)
	}
}

func TestParseUSBATExtraStatusFields(t *testing.T) {
	if !parseUSBATPSAttached("AT+CGATT?\r\n+CGATT: 1\r\nOK") {
		t.Fatalf("expected PSAttached=true")
	}
	if parseUSBATPSAttached("+CGATT: 0\r\nOK") {
		t.Fatalf("expected PSAttached=false")
	}
	if got := parseUSBATIMEI("AT+GSN\r\n867400012345678\r\nOK"); got != "867400012345678" {
		t.Fatalf("IMEI = %q", got)
	}
	if got := parseUSBATAPN(`+CGDCONT: 1,"IPV4V6","3gnet","0.0.0.0.0.0.0.0",0,0`); got != "3gnet" {
		t.Fatalf("APN = %q", got)
	}
}

func TestClassifyUSBATErrorRequiresConsecutiveTimeouts(t *testing.T) {
	timeoutErr := errors.New("USB AT command timed out before completion")
	noDevErr := errors.New("USB bulk write: LIBUSB_ERROR_NO_DEVICE")

	// First timeout while device is still present should count, not detach.
	action, next := classifyUSBATError(timeoutErr, 0, true)
	if action != usbATActionCountTimeout || next != 1 {
		t.Fatalf("1st timeout = (%v, %d), want (countTimeout, 1)", action, next)
	}
	// Second consecutive timeout detaches.
	action, next = classifyUSBATError(timeoutErr, 1, true)
	if action != usbATActionDetach || next != 2 {
		t.Fatalf("2nd timeout = (%v, %d), want (detach, 2)", action, next)
	}
	// Timeout when USB device disappeared detaches immediately.
	action, _ = classifyUSBATError(timeoutErr, 0, false)
	if action != usbATActionDetach {
		t.Fatalf("timeout with device absent = %v, want detach", action)
	}
	// Physical NO_DEVICE detaches immediately.
	action, _ = classifyUSBATError(noDevErr, 0, true)
	if action != usbATActionDetach {
		t.Fatalf("NO_DEVICE = %v, want detach", action)
	}
}

func TestStuckDHCPGraceShortEnoughForFastRecovery(t *testing.T) {
	if stuckDHCPPostReconnectGrace > 20*time.Second {
		t.Fatalf("stuckDHCPPostReconnectGrace = %s, want <= 20s so 30s DHCP failure rounds are not discarded", stuckDHCPPostReconnectGrace)
	}
}
