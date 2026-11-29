//go:build !darwin || !cgo

package main

func discoverPrimaryIPv4InterfaceNative() (string, bool) {
	return "", false
}
