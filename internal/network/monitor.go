package network

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HostnameFunc returns the system hostname.
type HostnameFunc func() (string, error)

// hostnameNone is the placeholder the Linux kernel reports when no hostname
// has been set (e.g. before DHCP or systemd-hostnamed has run).
const hostnameNone = "(none)"

// CommandRunner runs an external command and returns its standard output.
// It must give up when ctx is done.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// CommandContext kills only the direct child; if a grandchild holds
	// stdout open, Output would wait for it. WaitDelay keeps the bound.
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

// ssidLookupTimeout bounds each SSID lookup. The lookup runs inside every
// poll, so a tool that hangs would hold up every state update.
//
// wpa_cli is deliberately not used: under the shipped unit's PrivateTmp=true
// it waits for its reply on a socket under /tmp, wpa_supplicant sends the
// reply to the host's /tmp, and wpa_cli gives up only after its own 10 s
// timeout. That made every poll on a wifi host take 10 s.
const ssidLookupTimeout = 2 * time.Second

// Monitor watches network state and notifies subscribers of changes.
type Monitor struct {
	provider     NetlinkProvider
	pollInterval time.Duration
	verbose      bool
	logger       *log.Logger
	hostname     HostnameFunc
	runCmd       CommandRunner
	ssidTimeout  time.Duration

	// runCtx is the context Start was given; SSID lookups derive from it so
	// shutdown doesn't wait on them.
	runCtx context.Context

	// ssidWarned makes a failing SSID lookup visible once in the normal log
	// rather than on every poll (or never, without --verbose). Atomic for the
	// same reason as hostnameWarned.
	ssidWarned atomic.Bool

	// hostnameWarned ensures a failing hostname lookup is logged once rather
	// than on every poll. queryState runs from both the netlink and poll
	// goroutines, so this must be atomic.
	hostnameWarned atomic.Bool

	mu          sync.RWMutex
	state       State
	subscribers []chan State

	done chan struct{}
	wg   sync.WaitGroup
}

// MonitorOption is a functional option for configuring the Monitor.
type MonitorOption func(*Monitor)

// WithPollInterval sets the polling interval for the monitor.
func WithPollInterval(d time.Duration) MonitorOption {
	return func(m *Monitor) {
		m.pollInterval = d
	}
}

// WithVerbose enables verbose logging.
func WithVerbose(v bool) MonitorOption {
	return func(m *Monitor) {
		m.verbose = v
	}
}

// WithNetlinkProvider sets a custom netlink provider (for testing).
func WithNetlinkProvider(p NetlinkProvider) MonitorOption {
	return func(m *Monitor) {
		m.provider = p
	}
}

// WithHostnameFunc sets a custom hostname lookup (for testing).
func WithHostnameFunc(f HostnameFunc) MonitorOption {
	return func(m *Monitor) {
		m.hostname = f
	}
}

// WithCommandRunner sets how external commands (the SSID lookups) are run
// (for testing).
func WithCommandRunner(r CommandRunner) MonitorOption {
	return func(m *Monitor) {
		m.runCmd = r
	}
}

// WithLogger sets a custom logger.
func WithLogger(l *log.Logger) MonitorOption {
	return func(m *Monitor) {
		m.logger = l
	}
}

// NewMonitor creates a new network monitor.
func NewMonitor(opts ...MonitorOption) *Monitor {
	m := &Monitor{
		provider:     NewNetlinkProvider(),
		pollInterval: 30 * time.Second,
		state:        NewState(),
		done:         make(chan struct{}),
		logger:       log.New(os.Stderr, "[network] ", log.LstdFlags),
		hostname:     os.Hostname,
		runCmd:       execRunner,
		ssidTimeout:  ssidLookupTimeout,
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

// Start begins monitoring network state.
func (m *Monitor) Start(ctx context.Context) error {
	m.runCtx = ctx

	// Do initial state poll
	m.poll()

	// Try to start netlink subscription
	linkCh, addrCh, routeCh, netlinkDone, err := m.provider.Subscribe()
	if err != nil {
		if m.verbose {
			m.logger.Printf("netlink subscription failed, using polling only: %v", err)
		}
		// Fall back to polling-only mode
		m.wg.Add(1)
		go m.pollLoop(ctx)
		return nil
	}

	// Start event handler
	m.wg.Add(1)
	go m.eventLoop(ctx, linkCh, addrCh, routeCh, netlinkDone)

	// Start polling backup
	m.wg.Add(1)
	go m.pollLoop(ctx)

	return nil
}

// State returns the current network state.
func (m *Monitor) State() State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state
}

// Subscribe returns a channel that receives state updates.
func (m *Monitor) Subscribe() <-chan State {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch := make(chan State, 10)
	m.subscribers = append(m.subscribers, ch)
	return ch
}

// Stop stops the monitor and cleans up resources.
func (m *Monitor) Stop() {
	close(m.done)
	m.wg.Wait()

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ch := range m.subscribers {
		close(ch)
	}
	m.subscribers = nil
}

// eventLoop handles netlink events.
func (m *Monitor) eventLoop(ctx context.Context, linkCh <-chan LinkInfo, addrCh <-chan AddrInfo, routeCh <-chan RouteInfo, netlinkDone chan struct{}) {
	defer m.wg.Done()
	defer close(netlinkDone)

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.done:
			return
		case link, ok := <-linkCh:
			if !ok {
				return
			}
			if m.verbose {
				m.logger.Printf("netlink: link event: %s (up=%v running=%v)", link.Name, link.Up, link.Running)
			}
			m.poll()
		case _, ok := <-addrCh:
			if !ok {
				return
			}
			if m.verbose {
				m.logger.Printf("netlink: address event")
			}
			m.poll()
		case _, ok := <-routeCh:
			if !ok {
				return
			}
			if m.verbose {
				m.logger.Printf("netlink: route event")
			}
			m.poll()
		}
	}
}

// pollLoop periodically polls for network state.
func (m *Monitor) pollLoop(ctx context.Context) {
	defer m.wg.Done()

	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.done:
			return
		case <-ticker.C:
			m.poll()
		}
	}
}

// poll queries the current network state and updates if changed.
func (m *Monitor) poll() {
	newState := m.queryState()

	m.mu.Lock()
	changed := !m.state.Equal(newState)
	oldState := m.state
	if changed {
		// m.state is updated before subscribers are told, so State() is
		// never older than an update queued for them. The daemon relies on
		// this to drop stale updates (see Daemon.onStateUpdate).
		m.state = newState
	}
	subscribers := m.subscribers
	m.mu.Unlock()

	if changed {
		// A roam changes only the access point: say so, or the line
		// would read as a change to nothing.
		var link string
		if oldState.WifiSSID != newState.WifiSSID || oldState.WifiBSSID != newState.WifiBSSID {
			link = fmt.Sprintf(", ssid: %s → %s, bssid: %s → %s",
				oldState.WifiSSID, newState.WifiSSID, oldState.WifiBSSID, newState.WifiBSSID)
		}
		m.logger.Printf("state changed: %s/%s → %s/%s (wifi: %s → %s, ip: %s → %s%s)",
			oldState.Status, oldState.Type, newState.Status, newState.Type,
			oldState.WifiStatus, newState.WifiStatus,
			oldState.IP, newState.IP, link)
	}

	if changed {
		for _, ch := range subscribers {
			select {
			case ch <- newState:
			default:
				// Channel full, skip
			}
		}
	}
}

// queryState queries the current network state from the system.
func (m *Monitor) queryState() State {
	state := NewState()
	state.Host = m.getHostname()

	// Check for wifi hardware
	hasWifi := m.detectWifiHardware()
	if !hasWifi {
		state.WifiStatus = WifiStatusNoHardware
	}

	// Get links, addresses, and routes
	links, err := m.provider.Links()
	if err != nil {
		if m.verbose {
			m.logger.Printf("failed to get links: %v", err)
		}
		return state
	}

	routes, err := m.provider.Routes()
	if err != nil {
		if m.verbose {
			m.logger.Printf("failed to get routes: %v", err)
		}
		return state
	}

	// Find the primary interface (has default route)
	var primaryLink *LinkInfo
	var gateway string

	for _, route := range routes {
		if isDefaultRoute(route) && route.Gateway != nil {
			for i := range links {
				if links[i].Index == route.LinkIndex && links[i].Up && links[i].Running {
					primaryLink = &links[i]
					gateway = route.Gateway.String()
					break
				}
			}
			if primaryLink != nil {
				break
			}
		}
	}

	// If no default route, look for an interface with an IP
	if primaryLink == nil {
		for i := range links {
			link := &links[i]
			if !link.Up || !link.Running {
				continue
			}
			// Skip loopback, virtual and tunnel interfaces
			if isVirtualInterface(link.Name) {
				continue
			}

			addrs, err := m.provider.Addrs(link.Index)
			if err != nil {
				continue
			}
			if len(addrs) > 0 {
				primaryLink = link
				break
			}
		}
	}

	if primaryLink == nil {
		// No connected interface found
		state.Status = StatusDisconnected
		return state
	}

	// Get IP address for primary interface
	addrs, err := m.provider.Addrs(primaryLink.Index)
	if err != nil || len(addrs) == 0 {
		state.Status = StatusConnecting
		return state
	}

	state.Status = StatusConnected
	state.IP = addrs[0].IP.String()
	state.Gateway = gateway

	// Determine interface type
	if isWifiInterface(primaryLink.Name) {
		state.Type = TypeWifi
		state.WifiStatus = WifiStatusConnected
		state.WifiSSID, state.WifiBSSID = m.getWifiLink(primaryLink.Name)
	} else if isEthernetInterface(primaryLink.Name) {
		state.Type = TypeEthernet
	}

	// If the primary link isn't wifi (ethernet, a USB gadget, a modem, a VPN
	// holding the default route...) but wifi exists, check wifi separately;
	// otherwise a working wifi link would read as disconnected.
	if state.Type != TypeWifi && hasWifi {
		for _, link := range links {
			if isWifiInterface(link.Name) {
				if link.Up && link.Running {
					// Check if wifi has an IP
					wifiAddrs, err := m.provider.Addrs(link.Index)
					if err == nil && len(wifiAddrs) > 0 {
						state.WifiStatus = WifiStatusConnected
						state.WifiSSID, state.WifiBSSID = m.getWifiLink(link.Name)
					} else {
						state.WifiStatus = WifiStatusDisconnected
					}
				} else {
					state.WifiStatus = WifiStatusDisconnected
				}
				break
			}
		}
	}

	return state
}

// getHostname returns the system hostname, or "" if it cannot be determined
// or is not usable as an env var value.
//
// The lookup itself is os.Hostname, which is a plain syscall wrapper available
// on every platform Go builds for, so this needs no per-arch handling the way
// netlink does. What does vary is what the system reports: an unconfigured Pi
// returns "(none)" or an empty string, and the value ends up in a file that
// other services source as shell, so it is validated before being published.
func (m *Monitor) getHostname() string {
	host, err := m.hostname()
	if err != nil {
		// Log once: this polls every 30s and a broken lookup stays broken.
		if !m.hostnameWarned.Swap(true) {
			m.logger.Printf("failed to get hostname: %v (NETWORK_HOST will be empty)", err)
		}
		return ""
	}

	host = strings.TrimSpace(host)
	if host == "" || host == hostnameNone {
		return ""
	}

	if !isValidHostname(host) {
		if !m.hostnameWarned.Swap(true) {
			m.logger.Printf("hostname %q contains unexpected characters, NETWORK_HOST will be empty", host)
		}
		return ""
	}

	m.hostnameWarned.Store(false)
	return host
}

// isValidHostname reports whether host is safe to publish as an env var value.
// It accepts the RFC 1123 character set (letters, digits, hyphen, dot), which
// excludes everything that would break a consumer running `source` on the env
// file: whitespace, quotes, newlines, and shell metacharacters.
func isValidHostname(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

// detectWifiHardware checks if wifi hardware is present.
func (m *Monitor) detectWifiHardware() bool {
	links, err := m.provider.Links()
	if err != nil {
		return false
	}

	for _, link := range links {
		if isWifiInterface(link.Name) {
			return true
		}
	}
	return false
}

// getWifiLink attempts to get the current wifi SSID, and the BSSID (the
// access point's MAC) when the tool reports it.
//
// iw (nl80211) comes first: it is already a documented dependency, and like
// iwgetid it asks the kernel directly, so it can't hang the way wpa_cli does
// (see ssidLookupTimeout). It also gives the BSSID. iwgetid (wireless-tools)
// is the fallback, SSID only. Each lookup is bounded, so a wedged tool costs
// at most ssidTimeout per poll.
func (m *Monitor) getWifiLink(ifname string) (ssid, bssid string) {
	var errs []string
	for _, l := range []struct {
		name  string
		args  []string
		parse func(string) (string, string)
	}{
		{"iw", []string{"dev", ifname, "link"}, parseIwLink},
		{"iwgetid", []string{"-r", ifname}, func(out string) (string, string) { return parseIwgetidSSID(out), "" }},
	} {
		output, err := m.lookup(l.name, l.args...)
		if err == nil {
			if ssid, bssid := l.parse(output); ssid != "" {
				m.ssidWarned.Store(false)
				return ssid, bssid
			}
			err = errors.New("no SSID in output")
		}
		errs = append(errs, fmt.Sprintf("%s: %v", l.name, err))
	}
	if m.runCtx != nil && m.runCtx.Err() != nil {
		return "", "" // shutting down: the lookups were cancelled, not broken
	}
	if !m.ssidWarned.Swap(true) {
		m.logger.Printf("can't read the wifi SSID (%s); NETWORK_WIFI_SSID will be empty", strings.Join(errs, "; "))
	}
	return "", ""
}

// lookup runs one SSID lookup command under the timeout.
func (m *Monitor) lookup(name string, args ...string) (string, error) {
	run := m.runCmd
	if run == nil {
		run = execRunner
	}
	timeout := m.ssidTimeout
	if timeout <= 0 {
		timeout = ssidLookupTimeout
	}
	parent := m.runCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	output, err := run(ctx, name, args...)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("timed out after %v", timeout)
		}
		return "", err
	}
	return string(output), nil
}

// parseIwLink extracts the SSID and the BSSID from `iw dev <if> link`, whose
// first line is "Connected to <bssid> (on <if>)" when associated, and which
// reads "Not connected." when not. The BSSID is returned lower case, as
// NetworkManager and wpa_supplicant print it.
//
// iw prints the SSID escaped (print_ssid_escaped in iw's util.c): in the C
// locale every byte that isn't printable ASCII, every backslash, and a space
// at either end becomes \xNN. Since a backslash is always escaped itself,
// this is reversed exactly, giving the raw bytes iwgetid and NetworkManager
// report, which rememberWifiSSID's preferred-network match depends on.
func parseIwLink(output string) (ssid, bssid string) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimLeft(line, " \t")
		if rest, ok := strings.CutPrefix(line, "Connected to "); ok {
			if f := strings.Fields(rest); len(f) > 0 && isMAC(f[0]) {
				bssid = strings.ToLower(f[0])
			}
		}
		if s, ok := strings.CutPrefix(line, "SSID: "); ok {
			ssid = unescapeIwSSID(strings.TrimRight(s, "\r"))
		}
	}
	if ssid == "" {
		bssid = ""
	}
	return ssid, bssid
}

// isMAC reports whether s is a MAC address: six colon-separated hex pairs.
func isMAC(s string) bool {
	parts := strings.Split(s, ":")
	if len(parts) != 6 {
		return false
	}
	for _, p := range parts {
		if len(p) != 2 || strings.Trim(p, "0123456789abcdefABCDEF") != "" {
			return false
		}
	}
	return true
}

// unescapeIwSSID turns iw's \xNN escapes back into bytes; anything else is
// literal.
func unescapeIwSSID(s string) string {
	if !strings.Contains(s, `\x`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseIwgetidSSID takes `iwgetid -r` output: the raw SSID and a newline.
// Only the newline is removed; a space at either end is part of the SSID.
func parseIwgetidSSID(output string) string {
	return strings.TrimRight(output, "\r\n")
}
