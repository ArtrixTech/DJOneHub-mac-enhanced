//go:build darwin

package main

import (
	"os"
	"testing"
)

func TestProxyGuardLiveReadOnly(t *testing.T) {
	if os.Getenv("DJONEHUB_LIVE") == "" {
		t.Skip("set DJONEHUB_LIVE=1")
	}
	iface := discoverPhysicalPrimaryInterface()
	t.Logf("primary=%q physicalOK=%v", iface, probePhysicalInterface(iface))
	for _, p := range listCoreProcesses() {
		t.Logf("core pid=%d argv=%q", p.PID, p.Argv)
	}
	for _, c := range discoverProxyControllers(nil) {
		st, err := inspectProxyCore(c)
		t.Logf("controller %s (%s) state=%+v err=%v needsGuard=%v direct=%v", c.label(), c.Source, st, err, st.needsGuard(), probeCoreDirect(c))
	}
	t.Logf("bogus iface probe=%v", probePhysicalInterface("en0"))
}
