//go:build !darwin

package main

func proxyGuardSupported() bool { return false }

func discoverPhysicalPrimaryInterface() string { return "" }

func probePhysicalInterface(string) bool { return false }

func listCoreProcesses() []coreProcess { return nil }

func isPIDAlive(int) bool { return true }
