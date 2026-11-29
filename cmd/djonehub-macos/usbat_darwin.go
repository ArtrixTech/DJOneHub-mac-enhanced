//go:build darwin && cgo

package main

/*
#cgo pkg-config: libusb-1.0
#include <stdlib.h>
#include <libusb.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	djiUSBVendorID      = 0x2ca3
	djiUSBProductID     = 0x4006
	quectelUSBVendorID  = 0x2c7c
	quectelUSBProductID = 0x0125
)

// usbModuleIdentity enumerates the two USB identities used by the first-gen
// DJI/QDC507 module. The Quectel identity is the documented UAC/ADB layout;
// accepting both prevents the local controller from losing its modem after a
// deliberate, verified USB composition recovery.
type usbModuleIdentity struct {
	vendorID  int
	productID int
}

func (i usbModuleIdentity) String() string {
	return fmt.Sprintf("%04x:%04x", i.vendorID, i.productID)
}

var supportedUSBModuleIdentities = []usbModuleIdentity{
	{vendorID: djiUSBVendorID, productID: djiUSBProductID},
	{vendorID: quectelUSBVendorID, productID: quectelUSBProductID},
}

func isSupportedUSBModuleIdentity(vendorID, productID int) bool {
	for _, candidate := range supportedUSBModuleIdentities {
		if candidate.vendorID == vendorID && candidate.productID == productID {
			return true
		}
	}
	return false
}

func openSupportedUSBModuleDevice(ctx *C.libusb_context) (*C.libusb_device_handle, usbModuleIdentity) {
	for _, identity := range supportedUSBModuleIdentities {
		if handle := C.libusb_open_device_with_vid_pid(ctx, C.uint16_t(identity.vendorID), C.uint16_t(identity.productID)); handle != nil {
			return handle, identity
		}
	}
	return nil, usbModuleIdentity{}
}

type usbAT struct {
	ctx         *C.libusb_context
	handle      *C.libusb_device_handle
	identity    usbModuleIdentity
	iface       int
	endpointIn  byte
	endpointOut byte
	mu          sync.Mutex
}

type usbATCandidate struct {
	iface       int
	endpointIn  byte
	endpointOut byte
}

func openDJIUSBAT() (*usbAT, error) {
	var ctx *C.libusb_context
	if rc := C.libusb_init(&ctx); rc != 0 {
		return nil, fmt.Errorf("libusb init: %s", usbErrorName(rc))
	}
	handle, identity := openSupportedUSBModuleDevice(ctx)
	if handle == nil {
		C.libusb_exit(ctx)
		return nil, errors.New("DJI/Quectel USB AT device (2ca3:4006 or 2c7c:0125) not found")
	}
	candidates, err := usbATCandidates(handle)
	if err != nil {
		C.libusb_close(handle)
		C.libusb_exit(ctx)
		return nil, err
	}
	var lastErr error
	for _, candidate := range candidates {
		if rc := C.libusb_claim_interface(handle, C.int(candidate.iface)); rc != 0 {
			lastErr = fmt.Errorf("claim USB AT interface %d: %s", candidate.iface, usbErrorName(rc))
			continue
		}
		dev := &usbAT{
			ctx:         ctx,
			handle:      handle,
			identity:    identity,
			iface:       candidate.iface,
			endpointIn:  candidate.endpointIn,
			endpointOut: candidate.endpointOut,
		}
		if response, err := dev.Command("AT", 900*time.Millisecond); err == nil && atProbeSucceeded(response) {
			return dev, nil
		} else {
			if err == nil {
				err = fmt.Errorf("unexpected AT probe response %q", response)
			}
			lastErr = fmt.Errorf("probe USB AT interface %d out 0x%02x in 0x%02x: %w",
				candidate.iface, candidate.endpointOut, candidate.endpointIn, err)
		}
		C.libusb_release_interface(handle, C.int(candidate.iface))
	}
	C.libusb_close(handle)
	C.libusb_exit(ctx)
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("no USB bulk interface candidates found for DJI AT bridge")
}

func usbATCandidates(handle *C.libusb_device_handle) ([]usbATCandidate, error) {
	dev := C.libusb_get_device(handle)
	if dev == nil {
		return nil, errors.New("libusb device handle has no device")
	}
	var config *C.struct_libusb_config_descriptor
	if rc := C.libusb_get_active_config_descriptor(dev, &config); rc != 0 {
		return nil, fmt.Errorf("get active USB config descriptor: %s", usbErrorName(rc))
	}
	defer C.libusb_free_config_descriptor(config)

	var candidates []usbATCandidate
	interfaces := unsafe.Slice(config._interface, int(config.bNumInterfaces))
	for _, intf := range interfaces {
		altsettings := unsafe.Slice(intf.altsetting, int(intf.num_altsetting))
		for _, alt := range altsettings {
			// Skip non-AT USB classes so probing never tries to claim macOS
			// kernel-owned CDC ECM (class 2/10), USB Audio (class 1), or ADB
			// (class 255, subclass 66, protocol 1) interfaces.
			class := byte(alt.bInterfaceClass)
			subClass := byte(alt.bInterfaceSubClass)
			proto := byte(alt.bInterfaceProtocol)
			if class == 1 || class == 2 || class == 10 {
				continue
			}
			if class == 255 && subClass == 66 && proto == 1 {
				continue
			}
			var endpointIn, endpointOut byte
			endpoints := unsafe.Slice(alt.endpoint, int(alt.bNumEndpoints))
			for _, ep := range endpoints {
				attrs := byte(ep.bmAttributes) & byte(C.LIBUSB_TRANSFER_TYPE_MASK)
				if attrs != byte(C.LIBUSB_TRANSFER_TYPE_BULK) {
					continue
				}
				addr := byte(ep.bEndpointAddress)
				if addr&byte(C.LIBUSB_ENDPOINT_IN) != 0 {
					endpointIn = addr
				} else {
					endpointOut = addr
				}
			}
			if endpointIn != 0 && endpointOut != 0 {
				candidates = append(candidates, usbATCandidate{
					iface:       int(alt.bInterfaceNumber),
					endpointIn:  endpointIn,
					endpointOut: endpointOut,
				})
			}
		}
	}
	// Prefer interface 2 (the standard DJI/Quectel AT channel) first so we
	// avoid sending AT probes to diag/NMEA endpoints unless needed.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].iface == 2 {
			return true
		}
		if candidates[j].iface == 2 {
			return false
		}
		return candidates[i].iface < candidates[j].iface
	})
	return candidates, nil
}

func (u *usbAT) Close() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.handle == nil {
		return
	}
	C.libusb_release_interface(u.handle, C.int(u.iface))
	C.libusb_close(u.handle)
	C.libusb_exit(u.ctx)
	u.handle = nil
	u.ctx = nil
}

func (u *usbAT) Command(cmd string, timeout time.Duration) (string, error) {
	if u == nil {
		return "", errors.New("USB AT device is not open")
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", errors.New("AT command is empty")
	}
	if !strings.HasPrefix(strings.ToUpper(cmd), "AT") {
		return "", errors.New("command must start with AT")
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.handle == nil {
		return "", errors.New("USB AT device is not open")
	}

	u.drainLocked()
	payload := []byte(cmd + "\r")
	if err := u.bulkWriteLocked(u.endpointOut, payload, timeout); err != nil {
		return "", err
	}

	deadline := time.Now().Add(timeout)
	var chunks []string
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining > 900*time.Millisecond {
			remaining = 900 * time.Millisecond
		}
		data, err := u.bulkReadLocked(u.endpointIn, remaining)
		if err != nil {
			if errors.Is(err, errUSBTimeout) {
				continue
			}
			return strings.Join(chunks, ""), err
		}
		if len(data) == 0 {
			continue
		}
		chunks = append(chunks, string(data))
		joined := strings.Join(chunks, "")
		if atResponseComplete(joined) {
			return normalizeATResponse(joined), nil
		}
	}
	if len(chunks) == 0 {
		return "", errors.New("USB AT command timed out without response")
	}
	return normalizeATResponse(strings.Join(chunks, "")), errors.New("USB AT command timed out before completion")
}

// CommandWithPrompt executes an AT command that enters an interactive input
// state, then submits followUp after the modem returns its ">" prompt.
func (u *usbAT) CommandWithPrompt(cmd string, followUp []byte, timeout time.Duration) (string, error) {
	if u == nil {
		return "", errors.New("USB AT device is not open")
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", errors.New("AT command is empty")
	}
	if !strings.HasPrefix(strings.ToUpper(cmd), "AT") {
		return "", errors.New("command must start with AT")
	}
	if len(followUp) == 0 {
		return "", errors.New("interactive AT follow-up is empty")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.handle == nil {
		return "", errors.New("USB AT device is not open")
	}

	u.drainLocked()
	if err := u.bulkWriteLocked(u.endpointOut, []byte(cmd+"\r"), timeout); err != nil {
		return "", err
	}

	deadline := time.Now().Add(timeout)
	var response strings.Builder
	promptReceived := false
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining > 900*time.Millisecond {
			remaining = 900 * time.Millisecond
		}
		data, err := u.bulkReadLocked(u.endpointIn, remaining)
		if err != nil {
			if errors.Is(err, errUSBTimeout) {
				continue
			}
			return normalizeATResponse(response.String()), err
		}
		if len(data) == 0 {
			continue
		}
		response.Write(data)
		joined := response.String()

		if !promptReceived {
			if atResponseIsError(joined) {
				return normalizeATResponse(joined), nil
			}
			if !atResponseHasPrompt(joined) {
				continue
			}
			if err := u.bulkWriteLocked(u.endpointOut, followUp, time.Until(deadline)); err != nil {
				return normalizeATResponse(joined), err
			}
			promptReceived = true
			continue
		}

		if atResponseComplete(joined) {
			return normalizeATResponse(joined), nil
		}
	}

	if promptReceived {
		// ESC cancels a pending message editor on modems that still accept input.
		_ = u.bulkWriteLocked(u.endpointOut, []byte{0x1b}, 300*time.Millisecond)
	}
	if response.Len() == 0 {
		return "", errors.New("USB interactive AT command timed out without response")
	}
	return normalizeATResponse(response.String()), errors.New("USB interactive AT command timed out before completion")
}

var errUSBTimeout = errors.New("usb timeout")

func (u *usbAT) drainLocked() {
	for i := 0; i < 12; i++ {
		if _, err := u.bulkReadLocked(u.endpointIn, 10*time.Millisecond); err != nil {
			return
		}
	}
}

var (
	usbScanMu  sync.Mutex
	usbScanCtx *C.libusb_context
)

// discoverDJIUSBDeviceNative enumerates supported DJI/Quectel USB modules via
// libusb without spawning ioreg or opening/claiming any device handle.
func discoverDJIUSBDeviceNative() (*usbDeviceStatus, bool) {
	usbScanMu.Lock()
	defer usbScanMu.Unlock()
	if usbScanCtx == nil {
		if rc := C.libusb_init(&usbScanCtx); rc != 0 {
			return nil, false
		}
	}
	var list **C.libusb_device
	count := C.libusb_get_device_list(usbScanCtx, &list)
	if count < 0 {
		return nil, false
	}
	defer C.libusb_free_device_list(list, 1)

	devices := unsafe.Slice(list, int(count))
	for _, dev := range devices {
		var desc C.struct_libusb_device_descriptor
		if C.libusb_get_device_descriptor(dev, &desc) != 0 {
			continue
		}
		vid := int(desc.idVendor)
		pid := int(desc.idProduct)
		if !isSupportedUSBModuleIdentity(vid, pid) {
			continue
		}
		product, vendor := "DJI 4G Module", "DJI"
		if vid == djiUSBVendorID && pid == djiUSBProductID {
			product, vendor = "Baiwang", "BAIWANG"
		} else if vid == quectelUSBVendorID && pid == quectelUSBProductID {
			product, vendor = "EG25-G", "Quectel"
		}
		bus := uint32(C.libusb_get_bus_number(dev))
		addr := uint32(C.libusb_get_device_address(dev))
		status := &usbDeviceStatus{
			Product:    product,
			Vendor:     vendor,
			VendorID:   fmt.Sprintf("%04x", vid),
			ProductID:  fmt.Sprintf("%04x", pid),
			LocationID: fmt.Sprintf("usb:%02x:%02x", bus, addr),
			Speed:      libusbSpeedName(int(C.libusb_get_device_speed(dev))),
			Mode:       "vendor-specific USB mode",
		}
		var config *C.struct_libusb_config_descriptor
		if C.libusb_get_active_config_descriptor(dev, &config) == 0 && config != nil {
			interfaces := unsafe.Slice(config._interface, int(config.bNumInterfaces))
			for _, intf := range interfaces {
				if intf.num_altsetting <= 0 {
					continue
				}
				alt := unsafe.Slice(intf.altsetting, int(intf.num_altsetting))[0]
				status.Interfaces = append(status.Interfaces, usbInterfaceStatus{
					Number:    int(alt.bInterfaceNumber),
					Class:     int(alt.bInterfaceClass),
					Subclass:  int(alt.bInterfaceSubClass),
					Protocol:  int(alt.bInterfaceProtocol),
					Endpoints: int(alt.bNumEndpoints),
				})
			}
			C.libusb_free_config_descriptor(config)
		}
		sort.SliceStable(status.Interfaces, func(i, j int) bool {
			return status.Interfaces[i].Number < status.Interfaces[j].Number
		})
		if allVendorSpecific(status.Interfaces) {
			status.Mode = "vendor-specific QMI/diagnostic mode"
		}
		return status, true
	}
	return nil, true
}

func libusbSpeedName(speed int) string {
	switch speed {
	case C.LIBUSB_SPEED_LOW:
		return "low-speed"
	case C.LIBUSB_SPEED_FULL:
		return "full-speed"
	case C.LIBUSB_SPEED_HIGH:
		return "high-speed"
	case C.LIBUSB_SPEED_SUPER, C.LIBUSB_SPEED_SUPER_PLUS:
		return "super-speed"
	default:
		return ""
	}
}

func (u *usbAT) Description() string {
	if u == nil {
		return "USB AT"
	}
	return fmt.Sprintf("USB AT · %s interface %d out 0x%02x in 0x%02x",
		u.identity.String(), u.iface, u.endpointOut, u.endpointIn)
}

func (u *usbAT) bulkWriteLocked(endpoint byte, payload []byte, timeout time.Duration) error {
	var transferred C.int
	ptr := unsafe.Pointer(&payload[0])
	rc := C.libusb_bulk_transfer(
		u.handle,
		C.uchar(endpoint),
		(*C.uchar)(ptr),
		C.int(len(payload)),
		&transferred,
		C.uint(timeout.Milliseconds()),
	)
	if rc != 0 {
		return fmt.Errorf("USB bulk write: %s", usbErrorName(rc))
	}
	if int(transferred) != len(payload) {
		return fmt.Errorf("USB bulk write short transfer: %d/%d", int(transferred), len(payload))
	}
	return nil
}

func (u *usbAT) bulkReadLocked(endpoint byte, timeout time.Duration) ([]byte, error) {
	buf := make([]byte, 512)
	var transferred C.int
	rc := C.libusb_bulk_transfer(
		u.handle,
		C.uchar(endpoint),
		(*C.uchar)(unsafe.Pointer(&buf[0])),
		C.int(len(buf)),
		&transferred,
		C.uint(timeout.Milliseconds()),
	)
	if rc == C.LIBUSB_ERROR_TIMEOUT {
		return nil, errUSBTimeout
	}
	if rc != 0 {
		return nil, fmt.Errorf("USB bulk read: %s", usbErrorName(rc))
	}
	return buf[:int(transferred)], nil
}

func usbErrorName(rc C.int) string {
	return C.GoString(C.libusb_error_name(rc))
}

func normalizeATResponse(resp string) string {
	resp = strings.ReplaceAll(resp, "\r\r\n", "\r\n")
	resp = strings.TrimSpace(resp)
	lines := strings.Split(resp, "\n")
	filtered := lines[:0]
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\r\n")
}
