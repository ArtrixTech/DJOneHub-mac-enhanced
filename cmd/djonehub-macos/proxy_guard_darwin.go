//go:build darwin

package main

import (
	"context"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func proxyGuardSupported() bool { return true }

var scutilPrimaryInterface = regexp.MustCompile(`(?m)^\s*PrimaryInterface\s*:\s*(\S+)`)

// discoverPhysicalPrimaryInterface reads configd's primary interface, which
// stays the physical NIC even when a TUN core installs its own routes.
// Virtual/tunnel interfaces (e.g. ZeroTier feth*, utun*, bridge*) are ignored.
func discoverPhysicalPrimaryInterface() string {
	if iface, ok := discoverPrimaryIPv4InterfaceNative(); ok {
		if !isPhysicalEgressInterface(iface) {
			return ""
		}
		return iface
	}
	cmd := exec.Command("/usr/sbin/scutil")
	cmd.Stdin = strings.NewReader("show State:/Network/Global/IPv4\n")
	if out, err := cmd.Output(); err == nil {
		if m := scutilPrimaryInterface.FindSubmatch(out); m != nil {
			iface := string(m[1])
			if !isPhysicalEgressInterface(iface) {
				return ""
			}
			return iface
		}
		return ""
	}
	route := discoverMacDefaultRoute()
	if !isPhysicalEgressInterface(route.Interface) {
		return ""
	}
	return route.Interface
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || err == unix.EPERM
}

// probePhysicalInterface dials well-known addresses with the socket bound to
// iface (IP_BOUND_IF), bypassing any TUN routes. One success is enough.
func probePhysicalInterface(iface string) bool {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return false
	}
	dialer := net.Dialer{
		Timeout: 2 * time.Second,
		Control: func(_, _ string, raw syscall.RawConn) error {
			var sockErr error
			err := raw.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, ifi.Index)
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	results := make(chan bool, len(proxyGuardProbeHosts))
	for _, host := range proxyGuardProbeHosts {
		addr := net.JoinHostPort(host, "80")
		go func(addr string) {
			conn, err := dialer.DialContext(ctx, "tcp4", addr)
			if err == nil {
				conn.Close()
			}
			results <- err == nil
		}(addr)
	}
	for range proxyGuardProbeHosts {
		if <-results {
			return true
		}
	}
	return false
}

// isCoreBinaryName matches mihomo-family core executables (mihomo,
// mihomo-smart, verge-mihomo, clash-meta, clash-darwin, …) but not GUI apps
// or privileged helpers; parseCoreArgs then requires controller flags.
func isCoreBinaryName(name string) bool {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "helper") || strings.Contains(lower, " ") {
		return false
	}
	return strings.Contains(lower, "mihomo") || strings.Contains(lower, "clash")
}

func listCoreProcesses() []coreProcess {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		return nil
	}
	var procs []coreProcess
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), " ", 2)
		if len(fields) != 2 || !isCoreBinaryName(filepath.Base(strings.TrimSpace(fields[1]))) {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		argv, err := processArgv(pid)
		if err != nil || len(argv) == 0 {
			continue
		}
		procs = append(procs, coreProcess{PID: pid, Argv: argv})
	}
	return procs
}

// processArgv reads the argument string from ps (which may read other users'
// processes) and rebuilds argv with splitCoreArgs.
func processArgv(pid int) ([]string, error) {
	out, err := exec.Command("/bin/ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return nil, err
	}
	return splitCoreArgs(strings.TrimSpace(string(out))), nil
}
