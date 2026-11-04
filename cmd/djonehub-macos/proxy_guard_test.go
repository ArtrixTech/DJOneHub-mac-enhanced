package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCoreArgsClashParty(t *testing.T) {
	argv := []string{
		"/Applications/Clash Party.app/Contents/Resources/sidecar/mihomo-smart",
		"-d", "/Users/me/Library/Application Support/mihomo-party/work",
		"-ext-ctl-unix", "/tmp/mihomo-party-501-81873.sock",
	}
	got := parseCoreArgs(argv)
	if got.HomeDir != "/Users/me/Library/Application Support/mihomo-party/work" ||
		got.ExtCtlUnix != "/tmp/mihomo-party-501-81873.sock" || !got.HasControllerFlags {
		t.Fatalf("unexpected args: %+v", got)
	}
}

func TestParseCoreArgsEqualsAndDoubleDash(t *testing.T) {
	got := parseCoreArgs([]string{"verge-mihomo", "--ext-ctl=:9097", "-secret=s3", "-f", "c.yaml", "-v"})
	if got.ExtCtl != ":9097" || got.Secret != "s3" || got.ConfigFile != "c.yaml" {
		t.Fatalf("unexpected args: %+v", got)
	}
	if parseCoreArgs([]string{"Clash Party", "--type=renderer"}).HasControllerFlags {
		t.Fatal("GUI process flags must not look like a core")
	}
}

func TestControllerFromCorePrefersUnixAndFlags(t *testing.T) {
	read := func(path string) (coreControllerConfig, error) {
		if path != "/home/work/config.yaml" {
			return coreControllerConfig{}, errors.New("unexpected path " + path)
		}
		return coreControllerConfig{ExternalController: "0.0.0.0:9090", Secret: "fromfile"}, nil
	}
	c, ok := controllerFromCore(coreArgs{HomeDir: "/home/work"}, "p", read)
	if !ok || c.HTTP != "127.0.0.1:9090" || c.Secret != "fromfile" || c.Unix != "" {
		t.Fatalf("tcp controller: %+v", c)
	}
	c, ok = controllerFromCore(coreArgs{HomeDir: "/home/work", ExtCtlUnix: "ctl.sock", Secret: "flag"}, "p", read)
	if !ok || c.Unix != "/home/work/ctl.sock" || c.Secret != "flag" {
		t.Fatalf("unix controller: %+v", c)
	}
	if _, ok := controllerFromCore(coreArgs{}, "p", read); ok {
		t.Fatal("no controller expected without config or flags")
	}
}

func TestNormalizeControllerAddr(t *testing.T) {
	cases := map[string]string{
		":9090": "127.0.0.1:9090", "0.0.0.0:9097": "127.0.0.1:9097", "127.0.0.1:9090": "127.0.0.1:9090",
		"http://localhost:9090/": "127.0.0.1:9090", "[::]:9090": "127.0.0.1:9090", "": "", "9090": "",
	}
	for in, want := range cases {
		if got := normalizeControllerAddr(in); got != want {
			t.Errorf("normalizeControllerAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitCoreArgsKeepsSpacedPaths(t *testing.T) {
	line := "/Applications/Clash Party.app/Contents/Resources/sidecar/mihomo-smart -d /Users/me/Library/Application Support/mihomo-party/work -ext-ctl-unix /tmp/x.sock"
	got := splitCoreArgs(line)
	want := []string{
		"/Applications/Clash Party.app/Contents/Resources/sidecar/mihomo-smart",
		"-d", "/Users/me/Library/Application Support/mihomo-party/work",
		"-ext-ctl-unix", "/tmp/x.sock",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("argv = %q", got)
	}
	got = splitCoreArgs("/usr/local/bin/mihomo -f /a b/c.yaml -secret=x y -v")
	if strings.Join(got, "|") != "/usr/local/bin/mihomo|-f|/a b/c.yaml|-secret=x y|-v" {
		t.Fatalf("argv = %q", got)
	}
}

func TestProxyGuardDefaultsOnAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-guard.json")
	g := &proxyGuard{settingsPath: path}
	status, err := g.status()
	if err != nil || !status.Enabled {
		t.Fatalf("default must be enabled: %+v %v", status, err)
	}
	if err := g.setEnabled(false); err != nil {
		t.Fatal(err)
	}
	reloaded := &proxyGuard{settingsPath: path}
	if status, _ := reloaded.status(); status.Enabled {
		t.Fatal("disabled setting was not persisted")
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"enabled": false`) {
		t.Fatalf("settings file: %s", data)
	}
}

// fakeCore emulates the mihomo controller endpoints the guard uses.
func fakeCore(t *testing.T, directOK *bool, tunEnable *bool, patches *[]bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"meta":true,"version":"alpha"}`))
		case r.URL.Path == "/configs" && r.Method == http.MethodGet:
			if *tunEnable {
				_, _ = w.Write([]byte(`{"tun":{"enable":true,"auto-detect-interface":true}}`))
			} else {
				_, _ = w.Write([]byte(`{"tun":{"enable":false,"auto-detect-interface":true}}`))
			}
		case r.URL.Path == "/configs" && r.Method == http.MethodPatch:
			on := strings.Contains(readBody(r), `"enable":true`)
			*tunEnable = on
			*patches = append(*patches, on)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/proxies/DIRECT/delay":
			if *directOK {
				_, _ = w.Write([]byte(`{"delay":30}`))
			} else {
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = w.Write([]byte(`{"message":"Timeout"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func readBody(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 512)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

func TestControllerProbeAndToggle(t *testing.T) {
	directOK, tunEnable := false, true
	var patches []bool
	server := fakeCore(t, &directOK, &tunEnable, &patches)
	defer server.Close()
	c := proxyController{HTTP: strings.TrimPrefix(server.URL, "http://"), Secret: "s"}

	state, err := inspectProxyCore(c)
	if err != nil || !state.needsGuard() {
		t.Fatalf("state %+v err %v", state, err)
	}
	if probeCoreDirect(c) {
		t.Fatal("DIRECT probe must fail while the core is stuck")
	}
	if err := toggleCoreTun(c); err != nil {
		t.Fatal(err)
	}
	if len(patches) != 2 || patches[0] || !patches[1] || !tunEnable {
		t.Fatalf("expected off then on, got %v (tun=%v)", patches, tunEnable)
	}
	directOK = true
	if !probeCoreDirect(c) {
		t.Fatal("DIRECT probe must pass")
	}
}

func TestRestoreTunLeftOffReenables(t *testing.T) {
	directOK, tunEnable := true, false
	var patches []bool
	server := fakeCore(t, &directOK, &tunEnable, &patches)
	defer server.Close()
	c := proxyController{HTTP: strings.TrimPrefix(server.URL, "http://"), Secret: "s"}
	g := &proxyGuard{settingsPath: filepath.Join(t.TempDir(), "g.json")}
	g.markTunOff(c)
	g.restoreTunLeftOff()
	if !tunEnable || len(patches) != 1 || !patches[0] || len(g.tunOffByGuard) != 0 {
		t.Fatalf("tun=%v patches=%v pending=%d", tunEnable, patches, len(g.tunOffByGuard))
	}
}

func TestReserveToggleLimitsAndRespectsDisable(t *testing.T) {
	g := &proxyGuard{settingsPath: filepath.Join(t.TempDir(), "g.json")}
	if _, err := g.status(); err != nil {
		t.Fatal(err)
	}
	ep := &proxyGuardEpisode{}
	g.episode = ep
	for i := 0; i < proxyGuardWindowToggles; i++ {
		if !g.reserveToggle(ep) {
			t.Fatalf("toggle %d refused", i)
		}
	}
	if g.reserveToggle(ep) {
		t.Fatal("window limit not enforced")
	}
	g.recentToggles = nil
	if g.reserveToggle(&proxyGuardEpisode{}) {
		t.Fatal("stale episode must not toggle")
	}
	if err := g.setEnabled(false); err != nil {
		t.Fatal(err)
	}
	g.episode = ep
	if g.reserveToggle(ep) {
		t.Fatal("disabled guard must not toggle")
	}
}
