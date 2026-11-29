//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework SystemConfiguration -framework CoreFoundation
#include <SystemConfiguration/SystemConfiguration.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>

// Reads State:/Network/Global/IPv4 PrimaryInterface directly via
// SystemConfiguration without spawning /usr/sbin/scutil.
// Returns 1 if found, 0 if key/interface absent, -1 if SCDynamicStore failed.
static int djonehub_primary_ipv4_interface(SCDynamicStoreRef *store_slot, char *buf, size_t buflen) {
	if (*store_slot == NULL) {
		*store_slot = SCDynamicStoreCreate(NULL, CFSTR("com.jamie.djonehub.proxyguard"), NULL, NULL);
		if (*store_slot == NULL) {
			return -1;
		}
	}
	CFPropertyListRef val = SCDynamicStoreCopyValue(*store_slot, CFSTR("State:/Network/Global/IPv4"));
	if (val == NULL) {
		return 0;
	}
	int rc = 0;
	if (CFGetTypeID(val) == CFDictionaryGetTypeID()) {
		CFTypeRef iface = CFDictionaryGetValue((CFDictionaryRef)val, CFSTR("PrimaryInterface"));
		if (iface != NULL && CFGetTypeID(iface) == CFStringGetTypeID()) {
			if (CFStringGetCString((CFStringRef)iface, buf, (CFIndex)buflen, kCFStringEncodingUTF8)) {
				rc = 1;
			}
		}
	}
	CFRelease(val);
	return rc;
}
*/
import "C"

import (
	"sync"
	"unsafe"
)

var (
	primaryIfaceMu    sync.Mutex
	primaryIfaceStore C.SCDynamicStoreRef
)

func discoverPrimaryIPv4InterfaceNative() (string, bool) {
	primaryIfaceMu.Lock()
	defer primaryIfaceMu.Unlock()
	var buf [64]C.char
	rc := C.djonehub_primary_ipv4_interface(&primaryIfaceStore, (*C.char)(unsafe.Pointer(&buf[0])), C.size_t(len(buf)))
	if rc < 0 {
		return "", false
	}
	if rc == 0 {
		return "", true
	}
	return C.GoString(&buf[0]), true
}
