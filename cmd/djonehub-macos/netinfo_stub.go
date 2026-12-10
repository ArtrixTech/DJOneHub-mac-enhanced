//go:build !darwin || !cgo

package main

func discoverMacDefaultRouteNative() (macDefaultRoute, bool) {
	return macDefaultRoute{}, false
}

func discoverMacNetworkInterfacesNative() ([]macNetInterface, bool) {
	return nil, false
}

func discoverMacInterfaceCountersNative() (map[string]networkByteCounters, bool) {
	return nil, false
}

func discoverMacHardwarePortsNative() ([]macHardwarePort, bool) {
	return nil, false
}

func discoverMacNetworkServicesNative() ([]macNetworkService, bool) {
	return nil, false
}
