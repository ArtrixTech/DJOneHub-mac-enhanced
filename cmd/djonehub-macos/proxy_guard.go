package main

// Proxy TUN guard.
//
// Mihomo-family cores (Clash Party, Clash Verge Rev, ClashX Meta, …) with
// tun.auto-detect-interface can stay bound to a network interface that has
// just gone away. Their sing-tun monitor waits for one quiet second of route
// messages before re-checking the default route; the failing connections on
// the dead interface keep producing route messages, so the check can be
// postponed for minutes (observed 2026-11-04: Wi-Fi dropped at 16:01:01, the
// core kept dialing en0 until Wi-Fi returned at 16:04:23). Turning TUN off and
// on recreates the monitor and fixes it immediately.
//
// The guard watches the macOS primary interface. After a change it asks each
// running core to dial through DIRECT. If the core fails while a socket bound
// to the new physical interface succeeds, the core is stuck, and the guard
// toggles tun.enable through the core's external controller.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	proxyGuardPollInterval      = 2 * time.Second
	proxyGuardInterfaceDebounce = 2 * time.Second
	proxyGuardSettleDelay       = 4 * time.Second
	proxyGuardEpisodeTimeout    = 60 * time.Second
	proxyGuardToggleCooldown    = 15 * time.Second
	proxyGuardMaxToggles        = 2
	proxyGuardFailThreshold     = 2
	// Across episodes: a flapping Wi-Fi must not turn into repeated outages.
	proxyGuardWindowToggles = 4
	proxyGuardToggleWindow  = 10 * time.Minute
)

var nonPhysicalInterfacePrefixes = []string{
	"utun", "feth", "bridge", "awdl", "llw", "lo", "gif", "stf",
	"anpi", "ap", "ipsec", "ppp", "vmnet", "vmenet", "tailscale",
}

// isPhysicalEgressInterface filters out virtual, tunnel, loopback, and
// peer-to-peer interfaces (notably ZeroTier's feth* tap pair) so transient
// primary-interface fallbacks never trigger false TUN repair episodes.
func isPhysicalEgressInterface(iface string) bool {
	name := strings.ToLower(strings.TrimSpace(iface))
	if name == "" {
		return false
	}
	for _, prefix := range nonPhysicalInterfacePrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

var mihomoPartySockPID = regexp.MustCompile(`mihomo-party-\d+-(\d+)\.sock$`)

func isStaleControllerSocket(unixPath string) bool {
	m := mihomoPartySockPID.FindStringSubmatch(filepath.Base(unixPath))
	if len(m) != 2 {
		return false
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil || pid <= 0 {
		return false
	}
	return !isPIDAlive(pid)
}

// Probe targets are literal IPs so a DNS failure inside the core cannot be
// mistaken for a stuck interface binding. Both probes use the same hosts on
// port 80, so a network that filters one port cannot make them disagree.
var proxyGuardProbeHosts = []string{"223.5.5.5", "1.1.1.1"}

// proxyController is one reachable external controller of a running core.
type proxyController struct {
	Source string `json:"source"` // how it was found, e.g. "process 15438" or "settings"
	Unix   string `json:"unix,omitempty"`
	HTTP   string `json:"http,omitempty"` // host:port
	Secret string `json:"-"`
}

func (c proxyController) key() string {
	if c.Unix != "" {
		return "unix:" + c.Unix
	}
	return "http:" + c.HTTP
}

func (c proxyController) label() string {
	if c.Unix != "" {
		return c.Unix
	}
	return c.HTTP
}

// proxyGuardControllerOverride lets users add a controller that cannot be
// discovered from process arguments (for example a core embedded in a GUI).
type proxyGuardControllerOverride struct {
	Unix   string `json:"unix,omitempty"`
	HTTP   string `json:"http,omitempty"`
	Secret string `json:"secret,omitempty"`
}

type proxyGuardSettings struct {
	Enabled     *bool                          `json:"enabled,omitempty"`
	Controllers []proxyGuardControllerOverride `json:"controllers,omitempty"`
}

func (s proxyGuardSettings) enabled() bool { return s.Enabled == nil || *s.Enabled }

type proxyGuardStatus struct {
	Enabled          bool     `json:"enabled"`
	Supported        bool     `json:"supported"`
	PrimaryInterface string   `json:"primary_interface,omitempty"`
	Controllers      []string `json:"controllers"`
	LastEvent        string   `json:"last_event,omitempty"`
	LastEventAtMS    int64    `json:"last_event_at_ms,omitempty"`
	LastRepair       string   `json:"last_repair,omitempty"`
	LastRepairAtMS   int64    `json:"last_repair_at_ms,omitempty"`
}

type proxyGuardEpisode struct {
	iface      string
	startedAt  time.Time
	failures   map[string]int
	toggles    map[string]int
	lastToggle map[string]time.Time
	healthy    map[string]bool
}

type proxyGuard struct {
	mu               sync.Mutex
	settingsPath     string
	statePath        string
	settings         proxyGuardSettings
	loaded           bool
	primary          string
	pendingPrimary   string
	pendingPrimaryAt time.Time
	episode          *proxyGuardEpisode
	controllers      []proxyController
	lastEvent        string
	lastEventAt      time.Time
	lastRepair       string
	lastRepairAt     time.Time
	// recentToggles limits toggles across episodes (proxyGuardToggleWindow).
	recentToggles []time.Time
	// tunOffByGuard holds controllers this guard turned TUN off on but could
	// not confirm turned back on; persisted on disk and retried every tick
	// until they are on again, even across daemon restarts.
	tunOffByGuard map[string]proxyController
}

func newProxyGuard() *proxyGuard { return &proxyGuard{} }

func (g *proxyGuard) resolvedStatePathLocked() string {
	if g.statePath != "" {
		return g.statePath
	}
	if g.settingsPath != "" {
		return filepath.Join(filepath.Dir(g.settingsPath), "proxy-guard-state.json")
	}
	return ""
}

type proxyGuardPersistedState struct {
	TunOffByGuard []proxyController `json:"tun_off_by_guard,omitempty"`
}

func (g *proxyGuard) loadLocked() error {
	if g.loaded {
		return nil
	}
	if g.settingsPath == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		g.settingsPath = filepath.Join(configDir, "DJOneHub", "proxy-guard.json")
	}
	data, err := os.ReadFile(g.settingsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var settings proxyGuardSettings
	if len(data) > 0 {
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("parse %s: %w", g.settingsPath, err)
		}
	}
	g.settings = settings
	g.loadStateLocked()
	g.loaded = true
	return nil
}

func (g *proxyGuard) loadStateLocked() {
	path := g.resolvedStatePathLocked()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return
	}
	var persisted proxyGuardPersistedState
	if err := json.Unmarshal(data, &persisted); err != nil {
		log.Printf("proxy guard state parse failed (%s): %v", path, err)
		return
	}
	if len(persisted.TunOffByGuard) == 0 {
		return
	}
	if g.tunOffByGuard == nil {
		g.tunOffByGuard = map[string]proxyController{}
	}
	for _, c := range persisted.TunOffByGuard {
		if c.Unix != "" && isStaleControllerSocket(c.Unix) {
			continue
		}
		g.tunOffByGuard[c.key()] = c
	}
	if len(g.tunOffByGuard) > 0 {
		log.Printf("proxy guard: recovered %d pending TUN restore controller(s) from disk", len(g.tunOffByGuard))
	}
}

func (g *proxyGuard) persistStateLocked() {
	path := g.resolvedStatePathLocked()
	if path == "" {
		return
	}
	if len(g.tunOffByGuard) == 0 {
		_ = os.Remove(path)
		return
	}
	list := make([]proxyController, 0, len(g.tunOffByGuard))
	for _, c := range g.tunOffByGuard {
		list = append(list, c)
	}
	data, err := json.MarshalIndent(proxyGuardPersistedState{TunOffByGuard: list}, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (g *proxyGuard) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(g.settingsPath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(g.settings, "", "  ")
	if err != nil {
		return err
	}
	temporary := g.settingsPath + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, g.settingsPath)
}

func (g *proxyGuard) recordEventLocked(format string, args ...any) {
	g.lastEvent = fmt.Sprintf(format, args...)
	g.lastEventAt = time.Now()
	log.Printf("proxy guard: %s", g.lastEvent)
}

func (g *proxyGuard) status() (proxyGuardStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.loadLocked(); err != nil {
		return proxyGuardStatus{}, err
	}
	status := proxyGuardStatus{
		Enabled:          g.settings.enabled(),
		Supported:        proxyGuardSupported(),
		PrimaryInterface: g.primary,
		Controllers:      []string{},
		LastEvent:        g.lastEvent,
		LastRepair:       g.lastRepair,
	}
	for _, c := range g.controllers {
		status.Controllers = append(status.Controllers, c.label())
	}
	if !g.lastEventAt.IsZero() {
		status.LastEventAtMS = g.lastEventAt.UnixMilli()
	}
	if !g.lastRepairAt.IsZero() {
		status.LastRepairAtMS = g.lastRepairAt.UnixMilli()
	}
	return status, nil
}

func (g *proxyGuard) setEnabled(enabled bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.loadLocked(); err != nil {
		return err
	}
	previous := g.settings.Enabled
	g.settings.Enabled = &enabled
	if err := g.persistLocked(); err != nil {
		g.settings.Enabled = previous
		return err
	}
	if !enabled {
		g.episode = nil
	}
	return nil
}

func (g *proxyGuard) overridesSnapshot() []proxyGuardControllerOverride {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]proxyGuardControllerOverride(nil), g.settings.Controllers...)
}

func (a *app) startProxyGuard(ctx context.Context) {
	if !proxyGuardSupported() || a.proxyGuard == nil {
		return
	}
	ticker := time.NewTicker(proxyGuardPollInterval)
	defer ticker.Stop()
	started := false
	for {
		a.proxyGuard.tick(&started)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g *proxyGuard) tick(started *bool) {
	iface := discoverPhysicalPrimaryInterface()
	g.mu.Lock()
	if err := g.loadLocked(); err != nil {
		g.mu.Unlock()
		log.Printf("proxy guard settings: %v", err)
		return
	}
	enabled := g.settings.enabled()
	now := time.Now()
	if !*started {
		g.primary = iface
		g.pendingPrimary = ""
		g.pendingPrimaryAt = time.Time{}
	} else if iface == g.primary {
		g.pendingPrimary = ""
		g.pendingPrimaryAt = time.Time{}
	} else if iface == "" {
		// Lost all physical interfaces: clear current primary and abort any
		// episode targeting the dead interface so we don't spin for 60s.
		g.primary = ""
		g.pendingPrimary = ""
		g.pendingPrimaryAt = time.Time{}
		g.episode = nil
	} else {
		// Debounce new physical interface briefly to ignore rapid flaps.
		if g.pendingPrimary != iface {
			g.pendingPrimary = iface
			g.pendingPrimaryAt = now
		} else if now.Sub(g.pendingPrimaryAt) >= proxyGuardInterfaceDebounce {
			previous := g.primary
			g.primary = iface
			g.pendingPrimary = ""
			g.pendingPrimaryAt = time.Time{}
			if enabled {
				g.episode = &proxyGuardEpisode{
					iface:      iface,
					startedAt:  now,
					failures:   map[string]int{},
					toggles:    map[string]int{},
					lastToggle: map[string]time.Time{},
					healthy:    map[string]bool{},
				}
				g.recordEventLocked("主网卡 %s → %s，检查代理内核", displayInterface(previous), iface)
			}
		}
	}
	*started = true
	episode := g.episode
	leftOff := len(g.tunOffByGuard) > 0
	g.mu.Unlock()
	if leftOff {
		g.restoreTunLeftOff()
	}
	if episode != nil && enabled {
		g.stepEpisode(episode)
	}
}

// triggerWakeCheck starts a proxy verification episode after system wake
// without requiring a full daemon restart.
func (g *proxyGuard) triggerWakeCheck() {
	iface := discoverPhysicalPrimaryInterface()
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.loadLocked(); err != nil || !g.settings.enabled() || iface == "" {
		return
	}
	g.primary = iface
	g.pendingPrimary = ""
	g.pendingPrimaryAt = time.Time{}
	if g.episode != nil && g.episode.iface == iface {
		return
	}
	g.episode = &proxyGuardEpisode{
		iface:      iface,
		startedAt:  time.Now(),
		failures:   map[string]int{},
		toggles:    map[string]int{},
		lastToggle: map[string]time.Time{},
		healthy:    map[string]bool{},
	}
	g.recordEventLocked("系统唤醒，检查代理内核在 %s 上的连接", iface)
}

func displayInterface(name string) string {
	if name == "" {
		return "无"
	}
	return name
}

func (g *proxyGuard) endEpisode(episode *proxyGuardEpisode, format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.episode != episode {
		return
	}
	g.episode = nil
	g.recordEventLocked(format, args...)
}

func (g *proxyGuard) stepEpisode(ep *proxyGuardEpisode) {
	elapsed := time.Since(ep.startedAt)
	if elapsed < proxyGuardSettleDelay {
		return
	}
	if elapsed > proxyGuardEpisodeTimeout {
		g.endEpisode(ep, "%s 切换后 %d 秒内未确认代理内核恢复，停止检查",
			ep.iface, int(proxyGuardEpisodeTimeout.Seconds()))
		return
	}
	controllers := discoverProxyControllers(g.overridesSnapshot())
	g.mu.Lock()
	g.controllers = controllers
	g.mu.Unlock()

	guarded, pending := 0, 0
	for _, c := range controllers {
		k := c.key()
		if ep.healthy[k] {
			guarded++
			continue
		}
		state, err := inspectProxyCore(c)
		if err != nil || !state.needsGuard() {
			continue
		}
		guarded++
		if probeCoreDirect(c) {
			ep.healthy[k] = true
			continue
		}
		pending++
		// Only blame the core when the new interface itself has internet.
		if !probePhysicalInterface(ep.iface) {
			ep.failures[k] = 0
			continue
		}
		ep.failures[k]++
		if ep.failures[k] < proxyGuardFailThreshold || ep.toggles[k] >= proxyGuardMaxToggles ||
			time.Since(ep.lastToggle[k]) < proxyGuardToggleCooldown || !g.reserveToggle(ep) {
			continue
		}
		ep.toggles[k]++
		ep.lastToggle[k] = time.Now()
		ep.failures[k] = 0
		// Write-ahead persist before turning TUN off so a crash or kill
		// mid-toggle still recovers TUN on next startup.
		g.markTunOff(c)
		err = toggleCoreTun(c)
		if err == nil {
			g.clearTunOff(c)
		}
		g.recordRepair(c, ep.iface, err)
	}
	switch {
	case guarded == 0:
		g.endEpisode(ep, "未发现开启 TUN 自动识别网卡的代理内核")
	case pending == 0:
		g.endEpisode(ep, "代理内核已在 %s 上正常连接", ep.iface)
	}
}

// reserveToggle checks, under the lock, that this episode is still current
// (the user may have disabled the guard meanwhile) and that the cross-episode
// limit allows one more toggle, then records it.
func (g *proxyGuard) reserveToggle(ep *proxyGuardEpisode) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.episode != ep || !g.settings.enabled() {
		return false
	}
	now := time.Now()
	kept := g.recentToggles[:0]
	for _, at := range g.recentToggles {
		if now.Sub(at) < proxyGuardToggleWindow {
			kept = append(kept, at)
		}
	}
	g.recentToggles = kept
	if len(kept) >= proxyGuardWindowToggles {
		g.recordEventLocked("%d 分钟内已重启 TUN %d 次，暂停自动修复",
			int(proxyGuardToggleWindow.Minutes()), len(kept))
		return false
	}
	g.recentToggles = append(g.recentToggles, now)
	return true
}

func (g *proxyGuard) markTunOff(c proxyController) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tunOffByGuard == nil {
		g.tunOffByGuard = map[string]proxyController{}
	}
	g.tunOffByGuard[c.key()] = c
	g.persistStateLocked()
}

func (g *proxyGuard) clearTunOff(c proxyController) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tunOffByGuard == nil {
		return
	}
	if _, ok := g.tunOffByGuard[c.key()]; !ok {
		return
	}
	delete(g.tunOffByGuard, c.key())
	g.persistStateLocked()
}

// restoreTunLeftOff re-enables TUN on cores where a toggle failed halfway.
// It runs regardless of episodes so TUN is never left off by the guard.
func (g *proxyGuard) restoreTunLeftOff() {
	g.mu.Lock()
	pending := make([]proxyController, 0, len(g.tunOffByGuard))
	for _, c := range g.tunOffByGuard {
		pending = append(pending, c)
	}
	g.mu.Unlock()
	for _, c := range pending {
		if c.Unix != "" && isStaleControllerSocket(c.Unix) {
			g.clearTunOff(c)
			continue
		}
		state, err := inspectProxyCore(c)
		if err != nil {
			continue // controller gone or restarting; retry next tick
		}
		if !state.TunEnable {
			if err := patchCoreTun(c, true); err != nil {
				continue
			}
			if state, err = inspectProxyCore(c); err != nil || !state.TunEnable {
				continue
			}
		}
		g.mu.Lock()
		delete(g.tunOffByGuard, c.key())
		g.persistStateLocked()
		g.lastRepair = fmt.Sprintf("已恢复 %s 的 TUN", c.label())
		g.lastRepairAt = time.Now()
		g.mu.Unlock()
		log.Printf("proxy guard: TUN restored on %s", c.label())
	}
}

func (g *proxyGuard) recordRepair(c proxyController, iface string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.lastRepair = fmt.Sprintf("重启 %s 的 TUN 失败：%v", c.label(), err)
	} else {
		g.lastRepair = fmt.Sprintf("%s 仍绑定旧网卡，已重启 TUN 以切到 %s", c.label(), iface)
	}
	g.lastRepairAt = time.Now()
	log.Printf("proxy guard: %s", g.lastRepair)
}

type proxyCoreState struct {
	Meta                bool
	TunEnable           bool
	AutoDetectInterface bool
	InterfaceName       string
}

// needsGuard is true only for the configuration that has the bug: TUN on and
// the core choosing the outbound interface itself.
func (s proxyCoreState) needsGuard() bool {
	return s.Meta && s.TunEnable && s.AutoDetectInterface && s.InterfaceName == ""
}

func (c proxyController) client(timeout time.Duration) *http.Client {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	if c.Unix != "" {
		path := c.Unix
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

func (c proxyController) request(method, path string, query url.Values, body any, timeout time.Duration) ([]byte, int, error) {
	host := c.HTTP
	if c.Unix != "" {
		host = "localhost"
	}
	target := url.URL{Scheme: "http", Host: host, Path: path, RawQuery: query.Encode()}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = strings.NewReader(string(data))
	}
	req, err := http.NewRequest(method, target.String(), reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
	resp, err := c.client(timeout).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return data, resp.StatusCode, err
}

func inspectProxyCore(c proxyController) (proxyCoreState, error) {
	var state proxyCoreState
	data, code, err := c.request(http.MethodGet, "/version", nil, nil, 2*time.Second)
	if err != nil {
		return state, err
	}
	if code != http.StatusOK {
		return state, fmt.Errorf("/version HTTP %d", code)
	}
	var version struct {
		Meta    bool   `json:"meta"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		return state, err
	}
	state.Meta = version.Meta || strings.Contains(strings.ToLower(version.Version), "meta")
	data, code, err = c.request(http.MethodGet, "/configs", nil, nil, 2*time.Second)
	if err != nil {
		return state, err
	}
	if code != http.StatusOK {
		return state, fmt.Errorf("/configs HTTP %d", code)
	}
	var cfg struct {
		InterfaceName string `json:"interface-name"`
		Tun           struct {
			Enable              bool `json:"enable"`
			AutoDetectInterface bool `json:"auto-detect-interface"`
		} `json:"tun"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return state, err
	}
	state.TunEnable = cfg.Tun.Enable
	state.AutoDetectInterface = cfg.Tun.AutoDetectInterface
	state.InterfaceName = cfg.InterfaceName
	return state, nil
}

// probeCoreDirect asks the core to dial through DIRECT, which uses the same
// interface binding as all direct and proxied traffic.
func probeCoreDirect(c proxyController) bool {
	for _, host := range proxyGuardProbeHosts {
		query := url.Values{"url": {"http://" + host + "/"}, "timeout": {"2500"}}
		data, code, err := c.request(http.MethodGet, "/proxies/DIRECT/delay", query, nil, 4*time.Second)
		if err != nil || code != http.StatusOK {
			continue
		}
		var result struct {
			Delay int `json:"delay"`
		}
		if json.Unmarshal(data, &result) == nil && result.Delay > 0 {
			return true
		}
	}
	return false
}

// toggleCoreTun turns TUN off and on again. mihomo only rebuilds the TUN
// listener (and its default-interface monitor) when the TUN config changes,
// so a single PATCH with enable=true would be a no-op.
func toggleCoreTun(c proxyController) error {
	if err := patchCoreTun(c, false); err != nil {
		return fmt.Errorf("关闭 TUN：%w", err)
	}
	time.Sleep(time.Second)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		if lastErr = patchCoreTun(c, true); lastErr != nil {
			continue
		}
		state, err := inspectProxyCore(c)
		if err != nil {
			lastErr = err
			continue
		}
		if state.TunEnable {
			return nil
		}
		lastErr = errors.New("内核回读 TUN 仍为关闭")
	}
	return fmt.Errorf("重新开启 TUN：%w", lastErr)
}

func patchCoreTun(c proxyController, enable bool) error {
	body := map[string]any{"tun": map[string]any{"enable": enable}}
	data, code, err := c.request(http.MethodPatch, "/configs", nil, body, 10*time.Second)
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusOK {
		return fmt.Errorf("HTTP %d %s", code, strings.TrimSpace(string(data)))
	}
	return nil
}

func (a *app) getProxyGuard(w http.ResponseWriter, _ *http.Request) {
	status, err := a.proxyGuard.status()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (a *app) setProxyGuard(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := a.proxyGuard.setEnabled(body.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.getProxyGuard(w, r)
}

// coreArgs holds the mihomo command-line flags that locate its controller.
type coreArgs struct {
	HomeDir, ConfigFile, ExtCtl, ExtCtlUnix, Secret string
	HasControllerFlags                              bool
}

var coreStringFlags = map[string]bool{
	"d": true, "f": true, "ext-ctl": true, "ext-ctl-unix": true, "ext-ctl-pipe": true,
	"secret": true, "ext-ui": true, "config": true,
}

// parseCoreArgs follows Go flag syntax (-name value, -name=value, --name).
func parseCoreArgs(argv []string) coreArgs {
	var out coreArgs
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		value, hasValue := "", false
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name, value, hasValue = name[:eq], name[eq+1:], true
		}
		if !coreStringFlags[name] {
			continue
		}
		if !hasValue && i+1 < len(argv) {
			i++
			value = argv[i]
		}
		switch name {
		case "d":
			out.HomeDir = value
		case "f":
			out.ConfigFile = value
		case "ext-ctl":
			out.ExtCtl = value
		case "ext-ctl-unix":
			out.ExtCtlUnix = value
		case "secret":
			out.Secret = value
		}
		if name != "ext-ui" {
			out.HasControllerFlags = true
		}
	}
	return out
}

type coreControllerConfig struct {
	ExternalController     string `yaml:"external-controller"`
	ExternalControllerUnix string `yaml:"external-controller-unix"`
	Secret                 string `yaml:"secret"`
}

// controllerFromCore picks one controller for a running core: the unix socket
// when present (it needs no secret), otherwise the TCP controller. Flags
// override the config file, matching mihomo's own precedence.
func controllerFromCore(args coreArgs, source string, readConfig func(path string) (coreControllerConfig, error)) (proxyController, bool) {
	var cfg coreControllerConfig
	configPath := args.ConfigFile
	if configPath == "" && args.HomeDir != "" {
		configPath = filepath.Join(args.HomeDir, "config.yaml")
	} else if configPath != "" && !filepath.IsAbs(configPath) && args.HomeDir != "" {
		configPath = filepath.Join(args.HomeDir, configPath)
	}
	if configPath != "" {
		if parsed, err := readConfig(configPath); err == nil {
			cfg = parsed
		}
	}
	if args.ExtCtl != "" {
		cfg.ExternalController = args.ExtCtl
	}
	if args.ExtCtlUnix != "" {
		cfg.ExternalControllerUnix = args.ExtCtlUnix
	}
	if args.Secret != "" {
		cfg.Secret = args.Secret
	}
	c := proxyController{Source: source, Secret: cfg.Secret}
	if unixPath := strings.TrimSpace(cfg.ExternalControllerUnix); unixPath != "" {
		if !filepath.IsAbs(unixPath) && args.HomeDir != "" {
			unixPath = filepath.Join(args.HomeDir, unixPath)
		}
		c.Unix = unixPath
		return c, true
	}
	if addr := normalizeControllerAddr(cfg.ExternalController); addr != "" {
		c.HTTP = addr
		return c, true
	}
	return proxyController{}, false
}

// normalizeControllerAddr turns an external-controller value into a dialable
// loopback host:port. Wildcard listen hosts are reached through loopback.
func normalizeControllerAddr(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(strings.TrimPrefix(value, "http://"), "https://")
	value = strings.TrimSuffix(value, "/")
	if value == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil || port == "" {
		return ""
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]", "localhost":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func readCoreControllerConfig(path string) (coreControllerConfig, error) {
	var cfg coreControllerConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	err = yaml.Unmarshal(data, &cfg)
	return cfg, err
}

// coreProcess is one running process that looks like a mihomo-family core.
type coreProcess struct {
	PID  int
	Argv []string
}

// discoverProxyControllers returns the controllers of running cores, user
// overrides, and the conventional 127.0.0.1:9090 as a last resort. Entries
// that are not a mihomo core are filtered out later by inspectProxyCore.
func discoverProxyControllers(overrides []proxyGuardControllerOverride) []proxyController {
	var found []proxyController
	for _, o := range overrides {
		c := proxyController{Source: "settings", Unix: strings.TrimSpace(o.Unix), Secret: o.Secret}
		if c.Unix == "" {
			c.HTTP = normalizeControllerAddr(o.HTTP)
		}
		if c.Unix != "" || c.HTTP != "" {
			found = append(found, c)
		}
	}
	for _, p := range listCoreProcesses() {
		args := parseCoreArgs(p.Argv)
		if !args.HasControllerFlags {
			continue
		}
		if c, ok := controllerFromCore(args, fmt.Sprintf("process %d", p.PID), readCoreControllerConfig); ok {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		found = append(found, proxyController{Source: "default", HTTP: "127.0.0.1:9090"})
	}
	seen := map[string]bool{}
	unique := found[:0]
	for _, c := range found {
		if c.Unix != "" && isStaleControllerSocket(c.Unix) {
			continue
		}
		if seen[c.key()] {
			continue
		}
		seen[c.key()] = true
		unique = append(unique, c)
	}
	return unique
}

// splitCoreArgs rebuilds argv from a space-joined command line. ps loses the
// original boundaries, so a new argument starts only at a known core flag;
// any other word is joined back with a space. That keeps paths like
// ".../Application Support/..." intact.
func splitCoreArgs(line string) []string {
	var argv []string
	for _, word := range strings.Split(line, " ") {
		if word == "" {
			continue
		}
		name := strings.TrimLeft(word, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
		}
		isFlag := strings.HasPrefix(word, "-") && (coreStringFlags[name] || coreBoolFlags[name])
		previousIsValueFlag := false
		if n := len(argv); n > 0 && strings.HasPrefix(argv[n-1], "-") && !strings.Contains(argv[n-1], "=") {
			previousIsValueFlag = coreStringFlags[strings.TrimLeft(argv[n-1], "-")]
		}
		switch {
		case len(argv) == 0, isFlag, previousIsValueFlag:
			argv = append(argv, word)
		default:
			argv[len(argv)-1] += " " + word
		}
	}
	return argv
}

var coreBoolFlags = map[string]bool{"v": true, "t": true, "h": true, "m": true}
