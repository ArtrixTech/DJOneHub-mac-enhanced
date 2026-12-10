//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework SystemConfiguration -framework CoreFoundation
#include <SystemConfiguration/SystemConfiguration.h>
#include <CoreFoundation/CoreFoundation.h>
#include <arpa/inet.h>
#include <errno.h>
#include <ifaddrs.h>
#include <net/if.h>
#include <net/if_dl.h>
#include <net/if_media.h>
#include <net/route.h>
#include <netinet/in.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <sys/sysctl.h>
#include <unistd.h>

static void djonehub_copy_cfstring(CFStringRef str, char *buf, size_t buflen) {
	if (buflen == 0) {
		return;
	}
	buf[0] = '\0';
	if (str == NULL || CFGetTypeID(str) != CFStringGetTypeID()) {
		return;
	}
	if (!CFStringGetCString(str, buf, (CFIndex)buflen, kCFStringEncodingUTF8)) {
		buf[0] = '\0';
	}
}

// Reads State:/Network/Global/IPv4 PrimaryInterface and Router directly via
// SystemConfiguration without spawning /sbin/route or /usr/sbin/scutil.
// Returns 1 if key exists, 0 if absent, -1 if SCDynamicStore failed.
static int djonehub_default_ipv4_route(
	SCDynamicStoreRef *store_slot,
	char *iface_buf, size_t iface_len,
	char *gw_buf, size_t gw_len
) {
	if (iface_len > 0) iface_buf[0] = '\0';
	if (gw_len > 0) gw_buf[0] = '\0';
	if (*store_slot == NULL) {
		*store_slot = SCDynamicStoreCreate(NULL, CFSTR("com.jamie.djonehub.netinfo"), NULL, NULL);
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
		CFDictionaryRef dict = (CFDictionaryRef)val;
		CFTypeRef iface = CFDictionaryGetValue(dict, CFSTR("PrimaryInterface"));
		CFTypeRef router = CFDictionaryGetValue(dict, CFSTR("Router"));
		if (iface != NULL) {
			djonehub_copy_cfstring((CFStringRef)iface, iface_buf, iface_len);
			if (iface_buf[0] != '\0') {
				rc = 1;
			}
		}
		if (router != NULL) {
			djonehub_copy_cfstring((CFStringRef)router, gw_buf, gw_len);
		}
	}
	CFRelease(val);
	return rc;
}

typedef struct {
	char name[IFNAMSIZ];
	char status[16];
	char ipv4[INET_ADDRSTRLEN];
	char mac[24];
} djonehub_iface_info;

static void djonehub_query_link_status(int sock, const char *name, char *status, size_t status_len) {
	snprintf(status, status_len, "unknown");
	if (sock < 0 || name == NULL || name[0] == '\0') {
		return;
	}
	struct ifmediareq ifmr;
	memset(&ifmr, 0, sizeof(ifmr));
	strlcpy(ifmr.ifm_name, name, sizeof(ifmr.ifm_name));
	if (ioctl(sock, SIOCGIFMEDIA, &ifmr) == 0 && (ifmr.ifm_status & IFM_AVALID)) {
		if (ifmr.ifm_status & IFM_ACTIVE) {
			snprintf(status, status_len, "active");
		} else {
			snprintf(status, status_len, "inactive");
		}
	}
}

static int djonehub_find_or_add_iface(
	djonehub_iface_info **items,
	size_t *count,
	size_t *cap,
	const char *name
) {
	for (size_t i = 0; i < *count; i++) {
		if (strcmp((*items)[i].name, name) == 0) {
			return (int)i;
		}
	}
	if (*count >= *cap) {
		size_t new_cap = (*cap == 0) ? 16 : (*cap * 2);
		djonehub_iface_info *grown = (djonehub_iface_info *)realloc(*items, new_cap * sizeof(djonehub_iface_info));
		if (grown == NULL) {
			return -1;
		}
		*items = grown;
		*cap = new_cap;
	}
	int idx = (int)(*count);
	memset(&(*items)[idx], 0, sizeof(djonehub_iface_info));
	strlcpy((*items)[idx].name, name, sizeof((*items)[idx].name));
	strlcpy((*items)[idx].status, "unknown", sizeof((*items)[idx].status));
	(*count)++;
	return idx;
}

static int djonehub_list_interfaces(djonehub_iface_info **out_items, size_t *out_count) {
	*out_items = NULL;
	*out_count = 0;
	struct ifaddrs *ifap = NULL;
	if (getifaddrs(&ifap) != 0 || ifap == NULL) {
		return -1;
	}
	int sock = socket(AF_INET, SOCK_DGRAM, 0);
	djonehub_iface_info *items = NULL;
	size_t count = 0;
	size_t cap = 0;

	for (struct ifaddrs *ifa = ifap; ifa != NULL; ifa = ifa->ifa_next) {
		if (ifa->ifa_name == NULL || ifa->ifa_name[0] == '\0') {
			continue;
		}
		if (strncmp(ifa->ifa_name, "lo", 2) == 0 || strncmp(ifa->ifa_name, "utun", 4) == 0) {
			continue;
		}
		int idx = djonehub_find_or_add_iface(&items, &count, &cap, ifa->ifa_name);
		if (idx < 0) {
			free(items);
			if (sock >= 0) close(sock);
			freeifaddrs(ifap);
			return -1;
		}
		if (ifa->ifa_addr == NULL) {
			continue;
		}
		if (ifa->ifa_addr->sa_family == AF_LINK) {
			struct sockaddr_dl *sdl = (struct sockaddr_dl *)ifa->ifa_addr;
			if (sdl->sdl_alen == 6) {
				const unsigned char *ll = (const unsigned char *)LLADDR(sdl);
				snprintf(
					items[idx].mac,
					sizeof(items[idx].mac),
					"%02x:%02x:%02x:%02x:%02x:%02x",
					ll[0], ll[1], ll[2], ll[3], ll[4], ll[5]
				);
			}
		} else if (ifa->ifa_addr->sa_family == AF_INET) {
			struct sockaddr_in *sin = (struct sockaddr_in *)ifa->ifa_addr;
			char addr[INET_ADDRSTRLEN];
			if (inet_ntop(AF_INET, &sin->sin_addr, addr, sizeof(addr)) != NULL) {
				strlcpy(items[idx].ipv4, addr, sizeof(items[idx].ipv4));
			}
		}
	}
	for (size_t i = 0; i < count; i++) {
		djonehub_query_link_status(sock, items[i].name, items[i].status, sizeof(items[i].status));
	}
	if (sock >= 0) {
		close(sock);
	}
	freeifaddrs(ifap);
	*out_items = items;
	*out_count = count;
	return 0;
}

typedef struct {
	char name[IFNAMSIZ];
	uint64_t rx;
	uint64_t tx;
} djonehub_iface_counter;

// Reads 64-bit per-interface byte counters via NET_RT_IFLIST2 (RTM_IFINFO2),
// matching netstat -ibn without spawning a subprocess or wrapping at 4 GiB.
static int djonehub_list_interface_counters(djonehub_iface_counter **out_items, size_t *out_count) {
	*out_items = NULL;
	*out_count = 0;

	int mib[6] = {CTL_NET, PF_ROUTE, 0, 0, NET_RT_IFLIST2, 0};
	char *buf = NULL;
	size_t len = 0;
	for (int attempt = 0; attempt < 4; attempt++) {
		if (sysctl(mib, 6, NULL, &len, NULL, 0) != 0 || len == 0) {
			free(buf);
			return -1;
		}
		len += 4096;
		char *next_buf = (char *)realloc(buf, len);
		if (next_buf == NULL) {
			free(buf);
			return -1;
		}
		buf = next_buf;
		if (sysctl(mib, 6, buf, &len, NULL, 0) == 0) {
			break;
		}
		if (errno != ENOMEM || attempt == 3) {
			free(buf);
			return -1;
		}
	}

	djonehub_iface_counter *items = NULL;
	size_t count = 0;
	size_t cap = 0;

	char *lim = buf + len;
	for (char *next = buf; next + sizeof(struct if_msghdr) <= lim; ) {
		struct if_msghdr *ifm = (struct if_msghdr *)next;
		if (ifm->ifm_msglen == 0 || next + ifm->ifm_msglen > lim) {
			break;
		}
		if (ifm->ifm_type == RTM_IFINFO2 && ifm->ifm_msglen >= sizeof(struct if_msghdr2)) {
			struct if_msghdr2 *ifm2 = (struct if_msghdr2 *)ifm;
			size_t sdl_offset = sizeof(struct if_msghdr2);
			if (ifm->ifm_msglen >= sdl_offset + offsetof(struct sockaddr_dl, sdl_data)) {
				struct sockaddr_dl *sdl = (struct sockaddr_dl *)(next + sdl_offset);
				size_t nlen = (size_t)sdl->sdl_nlen;
				if (nlen > 0 && sdl_offset + offsetof(struct sockaddr_dl, sdl_data) + nlen <= ifm->ifm_msglen) {
					if (count >= cap) {
						size_t new_cap = (cap == 0) ? 16 : (cap * 2);
						djonehub_iface_counter *grown = (djonehub_iface_counter *)realloc(items, new_cap * sizeof(djonehub_iface_counter));
						if (grown == NULL) {
							free(items);
							free(buf);
							return -1;
						}
						items = grown;
						cap = new_cap;
					}
					size_t copy_len = nlen < (IFNAMSIZ - 1) ? nlen : (IFNAMSIZ - 1);
					memcpy(items[count].name, sdl->sdl_data, copy_len);
					items[count].name[copy_len] = '\0';
					items[count].rx = ifm2->ifm_data.ifi_ibytes;
					items[count].tx = ifm2->ifm_data.ifi_obytes;
					count++;
				}
			}
		}
		next += ifm->ifm_msglen;
	}

	free(buf);
	*out_items = items;
	*out_count = count;
	return 0;
}

typedef struct {
	char name[256];
	char device[64];
	char mac[32];
} djonehub_hw_port;

static int djonehub_append_hw_port(
	djonehub_hw_port **items,
	size_t *count,
	size_t *cap,
	SCNetworkInterfaceRef iface
) {
	if (iface == NULL) {
		return 0;
	}
	char dev[64];
	djonehub_copy_cfstring(SCNetworkInterfaceGetBSDName(iface), dev, sizeof(dev));
	if (dev[0] == '\0') {
		return 0;
	}
	for (size_t i = 0; i < *count; i++) {
		if (strcmp((*items)[i].device, dev) == 0) {
			return 0;
		}
	}
	if (*count >= *cap) {
		size_t new_cap = (*cap == 0) ? 16 : (*cap * 2);
		djonehub_hw_port *grown = (djonehub_hw_port *)realloc(*items, new_cap * sizeof(djonehub_hw_port));
		if (grown == NULL) {
			return -1;
		}
		*items = grown;
		*cap = new_cap;
	}
	djonehub_hw_port *dst = &(*items)[*count];
	memset(dst, 0, sizeof(*dst));
	djonehub_copy_cfstring(SCNetworkInterfaceGetLocalizedDisplayName(iface), dst->name, sizeof(dst->name));
	strlcpy(dst->device, dev, sizeof(dst->device));
	djonehub_copy_cfstring(SCNetworkInterfaceGetHardwareAddressString(iface), dst->mac, sizeof(dst->mac));
	(*count)++;
	return 0;
}

static int djonehub_list_hardware_ports(djonehub_hw_port **out_items, size_t *out_count) {
	*out_items = NULL;
	*out_count = 0;

	CFArrayRef ifaces = SCNetworkInterfaceCopyAll();
	if (ifaces == NULL) {
		return -1;
	}
	djonehub_hw_port *items = NULL;
	size_t count = 0;
	size_t cap = 0;

	CFIndex n = CFArrayGetCount(ifaces);
	for (CFIndex i = 0; i < n; i++) {
		SCNetworkInterfaceRef iface = (SCNetworkInterfaceRef)CFArrayGetValueAtIndex(ifaces, i);
		if (djonehub_append_hw_port(&items, &count, &cap, iface) != 0) {
			free(items);
			CFRelease(ifaces);
			return -1;
		}
	}
	CFRelease(ifaces);

	SCPreferencesRef prefs = SCPreferencesCreate(NULL, CFSTR("com.jamie.djonehub.netinfo"), NULL);
	if (prefs != NULL) {
		SCNetworkSetRef set = SCNetworkSetCopyCurrent(prefs);
		if (set != NULL) {
			CFArrayRef services = SCNetworkSetCopyServices(set);
			if (services != NULL) {
				CFIndex sn = CFArrayGetCount(services);
				for (CFIndex i = 0; i < sn; i++) {
					SCNetworkServiceRef svc = (SCNetworkServiceRef)CFArrayGetValueAtIndex(services, i);
					SCNetworkInterfaceRef iface = SCNetworkServiceGetInterface(svc);
					if (iface != NULL) {
						CFStringRef itype = SCNetworkInterfaceGetInterfaceType(iface);
						if (itype != NULL && CFEqual(itype, CFSTR("Bridge"))) {
							if (djonehub_append_hw_port(&items, &count, &cap, iface) != 0) {
								free(items);
								CFRelease(services);
								CFRelease(set);
								CFRelease(prefs);
								return -1;
							}
						}
					}
				}
				CFRelease(services);
			}
			CFRelease(set);
		}
		CFRelease(prefs);
	}

	*out_items = items;
	*out_count = count;
	return 0;
}

typedef struct {
	char name[256];
	char hardware_port[256];
	char device[64];
	int disabled;
} djonehub_net_service;

static void djonehub_extract_service_interface(
	SCNetworkServiceRef svc,
	char *hw_buf, size_t hw_len,
	char *dev_buf, size_t dev_len
) {
	if (hw_len > 0) hw_buf[0] = '\0';
	if (dev_len > 0) dev_buf[0] = '\0';
	SCNetworkInterfaceRef cur = SCNetworkServiceGetInterface(svc);
	SCNetworkInterfaceRef first = cur;
	while (cur != NULL) {
		char dev[64];
		djonehub_copy_cfstring(SCNetworkInterfaceGetBSDName(cur), dev, sizeof(dev));
		if (dev[0] != '\0') {
			strlcpy(dev_buf, dev, dev_len);
			djonehub_copy_cfstring(SCNetworkInterfaceGetLocalizedDisplayName(cur), hw_buf, hw_len);
			if (hw_buf[0] == '\0' && first != NULL) {
				djonehub_copy_cfstring(SCNetworkInterfaceGetLocalizedDisplayName(first), hw_buf, hw_len);
			}
			return;
		}
		cur = SCNetworkInterfaceGetInterface(cur);
	}
	if (first != NULL) {
		djonehub_copy_cfstring(SCNetworkInterfaceGetLocalizedDisplayName(first), hw_buf, hw_len);
	}
}

static int djonehub_append_net_service(
	djonehub_net_service **items,
	size_t *count,
	size_t *cap,
	SCNetworkServiceRef svc
) {
	if (svc == NULL) {
		return 0;
	}
	char name[256];
	djonehub_copy_cfstring(SCNetworkServiceGetName(svc), name, sizeof(name));
	if (name[0] == '\0') {
		return 0;
	}
	if (*count >= *cap) {
		size_t new_cap = (*cap == 0) ? 16 : (*cap * 2);
		djonehub_net_service *grown = (djonehub_net_service *)realloc(*items, new_cap * sizeof(djonehub_net_service));
		if (grown == NULL) {
			return -1;
		}
		*items = grown;
		*cap = new_cap;
	}
	djonehub_net_service *dst = &(*items)[*count];
	memset(dst, 0, sizeof(*dst));
	strlcpy(dst->name, name, sizeof(dst->name));
	djonehub_extract_service_interface(svc, dst->hardware_port, sizeof(dst->hardware_port), dst->device, sizeof(dst->device));
	dst->disabled = SCNetworkServiceGetEnabled(svc) ? 0 : 1;
	(*count)++;
	return 0;
}

static int djonehub_list_network_services(djonehub_net_service **out_items, size_t *out_count) {
	*out_items = NULL;
	*out_count = 0;

	SCPreferencesRef prefs = SCPreferencesCreate(NULL, CFSTR("com.jamie.djonehub.netinfo"), NULL);
	if (prefs == NULL) {
		return -1;
	}
	SCNetworkSetRef set = SCNetworkSetCopyCurrent(prefs);
	if (set == NULL) {
		CFRelease(prefs);
		return -1;
	}
	CFArrayRef services = SCNetworkSetCopyServices(set);
	if (services == NULL) {
		CFRelease(set);
		CFRelease(prefs);
		return -1;
	}
	CFIndex total = CFArrayGetCount(services);
	unsigned char *emitted = (unsigned char *)calloc((size_t)(total > 0 ? total : 1), 1);
	if (emitted == NULL) {
		CFRelease(services);
		CFRelease(set);
		CFRelease(prefs);
		return -1;
	}

	djonehub_net_service *items = NULL;
	size_t count = 0;
	size_t cap = 0;

	CFArrayRef order = SCNetworkSetGetServiceOrder(set);
	if (order != NULL) {
		CFIndex on = CFArrayGetCount(order);
		for (CFIndex i = 0; i < on; i++) {
			CFStringRef wanted_id = (CFStringRef)CFArrayGetValueAtIndex(order, i);
			if (wanted_id == NULL) continue;
			for (CFIndex j = 0; j < total; j++) {
				if (emitted[j]) continue;
				SCNetworkServiceRef svc = (SCNetworkServiceRef)CFArrayGetValueAtIndex(services, j);
				CFStringRef sid = SCNetworkServiceGetServiceID(svc);
				if (sid != NULL && CFEqual(wanted_id, sid)) {
					emitted[j] = 1;
					if (djonehub_append_net_service(&items, &count, &cap, svc) != 0) {
						free(items);
						free(emitted);
						CFRelease(services);
						CFRelease(set);
						CFRelease(prefs);
						return -1;
					}
					break;
				}
			}
		}
	} else {
		for (CFIndex j = 0; j < total; j++) {
			SCNetworkServiceRef svc = (SCNetworkServiceRef)CFArrayGetValueAtIndex(services, j);
			if (djonehub_append_net_service(&items, &count, &cap, svc) != 0) {
				free(items);
				free(emitted);
				CFRelease(services);
				CFRelease(set);
				CFRelease(prefs);
				return -1;
			}
		}
	}

	free(emitted);
	CFRelease(services);
	CFRelease(set);
	CFRelease(prefs);
	*out_items = items;
	*out_count = count;
	return 0;
}
*/
import "C"

import (
	"strings"
	"sync"
	"unsafe"
)

var (
	netInfoStoreMu sync.Mutex
	netInfoStore   C.SCDynamicStoreRef
)

func discoverMacDefaultRouteNative() (macDefaultRoute, bool) {
	netInfoStoreMu.Lock()
	defer netInfoStoreMu.Unlock()
	var ifaceBuf [64]C.char
	var gwBuf [64]C.char
	rc := C.djonehub_default_ipv4_route(
		&netInfoStore,
		(*C.char)(unsafe.Pointer(&ifaceBuf[0])), C.size_t(len(ifaceBuf)),
		(*C.char)(unsafe.Pointer(&gwBuf[0])), C.size_t(len(gwBuf)),
	)
	if rc < 0 {
		return macDefaultRoute{}, false
	}
	if rc == 0 {
		return macDefaultRoute{}, true
	}
	return macDefaultRoute{
		Interface: C.GoString(&ifaceBuf[0]),
		Gateway:   C.GoString(&gwBuf[0]),
	}, true
}

func discoverMacNetworkInterfacesNative() ([]macNetInterface, bool) {
	var raw *C.djonehub_iface_info
	var count C.size_t
	if C.djonehub_list_interfaces(&raw, &count) != 0 {
		return nil, false
	}
	defer C.free(unsafe.Pointer(raw))
	if count == 0 || raw == nil {
		return nil, true
	}
	entries := unsafe.Slice(raw, int(count))
	out := make([]macNetInterface, 0, len(entries))
	for i := range entries {
		name := C.GoString(&entries[i].name[0])
		if name == "" {
			continue
		}
		out = append(out, macNetInterface{
			Name:   name,
			Status: C.GoString(&entries[i].status[0]),
			IPv4:   C.GoString(&entries[i].ipv4[0]),
			MAC:    C.GoString(&entries[i].mac[0]),
			Kind:   classifyMacInterfaceName(name),
		})
	}
	return out, true
}

func discoverMacInterfaceCountersNative() (map[string]networkByteCounters, bool) {
	var raw *C.djonehub_iface_counter
	var count C.size_t
	if C.djonehub_list_interface_counters(&raw, &count) != 0 {
		return nil, false
	}
	defer C.free(unsafe.Pointer(raw))
	counters := make(map[string]networkByteCounters, int(count))
	if count == 0 || raw == nil {
		return counters, true
	}
	entries := unsafe.Slice(raw, int(count))
	for i := range entries {
		name := C.GoString(&entries[i].name[0])
		if name == "" {
			continue
		}
		counters[name] = networkByteCounters{
			RX: uint64(entries[i].rx),
			TX: uint64(entries[i].tx),
		}
	}
	return counters, true
}

func discoverMacHardwarePortsNative() ([]macHardwarePort, bool) {
	var raw *C.djonehub_hw_port
	var count C.size_t
	if C.djonehub_list_hardware_ports(&raw, &count) != 0 {
		return nil, false
	}
	defer C.free(unsafe.Pointer(raw))
	if count == 0 || raw == nil {
		return nil, true
	}
	entries := unsafe.Slice(raw, int(count))
	ports := make([]macHardwarePort, 0, len(entries))
	for i := range entries {
		dev := strings.TrimSpace(C.GoString(&entries[i].device[0]))
		if dev == "" {
			continue
		}
		ports = append(ports, macHardwarePort{
			Name:   strings.TrimSpace(C.GoString(&entries[i].name[0])),
			Device: dev,
			MAC:    strings.ToLower(strings.TrimSpace(C.GoString(&entries[i].mac[0]))),
		})
	}
	return ports, true
}

func discoverMacNetworkServicesNative() ([]macNetworkService, bool) {
	var raw *C.djonehub_net_service
	var count C.size_t
	if C.djonehub_list_network_services(&raw, &count) != 0 {
		return nil, false
	}
	defer C.free(unsafe.Pointer(raw))
	if count == 0 || raw == nil {
		return nil, true
	}
	entries := unsafe.Slice(raw, int(count))
	services := make([]macNetworkService, 0, len(entries))
	for i := range entries {
		name := strings.TrimSpace(C.GoString(&entries[i].name[0]))
		if name == "" {
			continue
		}
		services = append(services, macNetworkService{
			Name:         name,
			HardwarePort: strings.TrimSpace(C.GoString(&entries[i].hardware_port[0])),
			Device:       strings.TrimSpace(C.GoString(&entries[i].device[0])),
			Disabled:     entries[i].disabled != 0,
		})
	}
	return services, true
}
