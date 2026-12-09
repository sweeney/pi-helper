package wifi

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// NMWifiConnections returns the names of NetworkManager connections whose type
// is "802-11-wireless". Returns nil (not an error) if nmcli is not installed.
// ctx bounds the call, so a wedged NetworkManager can't hang the caller.
func NMWifiConnections(ctx context.Context) ([]string, error) {
	// --terse gives machine-readable output: NAME:UUID:TYPE:DEVICE
	out, err := exec.CommandContext(ctx, "nmcli", "--terse", "--fields", "NAME,TYPE", "connection", "show").CombinedOutput()
	if err != nil {
		if isExecNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("nmcli connection show: %w: %s", err, out)
	}
	return parseNMConnections(string(out)), nil
}

// parseNMConnections extracts wifi connection names from nmcli --terse output.
// Each line is "NAME:TYPE" (colon-separated).
func parseNMConnections(output string) []string {
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if parts[1] == "802-11-wireless" {
			names = append(names, parts[0])
		}
	}
	return names
}

// NMAutoconnectRetries returns the autoconnect-retries value for a connection.
// 0 means infinite, -1 means default (usually 4).
func NMAutoconnectRetries(ctx context.Context, connName string) (int, error) {
	out, err := exec.CommandContext(ctx, "nmcli", "--terse", "--fields", "connection.autoconnect-retries",
		"connection", "show", connName).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("nmcli connection show %q: %w: %s", connName, err, out)
	}
	return parseAutoconnectRetries(string(out)), nil
}

// parseAutoconnectRetries extracts the integer value from nmcli --terse output.
// The line is "connection.autoconnect-retries:0" or "connection.autoconnect-retries:-1".
func parseAutoconnectRetries(output string) int {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.HasPrefix(line, "connection.autoconnect-retries:") {
			val := strings.TrimPrefix(line, "connection.autoconnect-retries:")
			var n int
			fmt.Sscanf(val, "%d", &n)
			return n
		}
	}
	return -1
}

// NMSetAutoconnectRetries sets autoconnect-retries for a connection.
// Use 0 for infinite retries.
func NMSetAutoconnectRetries(ctx context.Context, connName string, retries int) error {
	out, err := exec.CommandContext(ctx, "nmcli", "connection", "modify", connName,
		"connection.autoconnect-retries", fmt.Sprintf("%d", retries)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("nmcli connection modify %q: %w: %s", connName, err, out)
	}
	return nil
}

func isExecNotFound(err error) bool {
	return strings.Contains(err.Error(), exec.ErrNotFound.Error())
}

// NMConnectionSSID returns the SSID configured on a wifi connection. The
// connection's NAME is not reliably the SSID — netplan, for instance, names
// connections like "netplan-wlan0-example.net" for SSID "example.net" — so callers
// matching a live SSID to a saved connection must read this field.
func NMConnectionSSID(ctx context.Context, connName string) (string, error) {
	out, err := exec.CommandContext(ctx, "nmcli", "--terse", "--fields", "802-11-wireless.ssid",
		"connection", "show", connName).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("nmcli connection show %q: %w: %s", connName, err, out)
	}
	return parseConnectionSSID(string(out)), nil
}

// parseConnectionSSID extracts the SSID from nmcli --terse output. The line is
// "802-11-wireless.ssid:example.net". Returns "" if the field is absent or unset.
func parseConnectionSSID(output string) string {
	const prefix = "802-11-wireless.ssid:"
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.HasPrefix(line, prefix) {
			ssid := unescapeNMTerse(strings.TrimPrefix(line, prefix))
			// nmcli prints "--" for an unset field.
			if ssid == "--" {
				return ""
			}
			return ssid
		}
	}
	return ""
}

// unescapeNMTerse undoes nmcli's --terse escaping, which backslash-escapes the
// ":" field separator and literal backslashes within a value.
func unescapeNMTerse(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Bounds on how long nmcli waits for one activation. A Pi Zero W associates
// and gets an address in about 10s on a good link.
const (
	maxConnectionUpWait = 45 * time.Second
	// minConnectionUpWait is the shortest wait asked for when time allows;
	// floorConnectionUpWait is the least ever asked for (nmcli takes whole
	// seconds, and --wait 0 means "don't wait").
	minConnectionUpWait   = 5 * time.Second
	floorConnectionUpWait = 1 * time.Second
	// deadlineMargin leaves time for nmcli to report before ctx kills it.
	deadlineMargin = 2 * time.Second
)

// connectionUpWait is nmcli's --wait for an activation under ctx: at most
// maxConnectionUpWait, and shorter when ctx's deadline is nearer, so nmcli
// gives up and reports before the context kills it. The daemon gives each
// candidate connection its own share of the attempt's deadline
// (--wifi-recovery-timeout), so this is what keeps one slow candidate from
// starving the rest. The wait never exceeds the time left, even when that is
// under minConnectionUpWait.
//
// It bounds how long nmcli waits, not the activation: NetworkManager carries
// on activating after --wait expires, until the next candidate's
// "connection up" replaces it.
func connectionUpWait(ctx context.Context, now time.Time) time.Duration {
	wait := maxConnectionUpWait
	if dl, ok := ctx.Deadline(); ok {
		rem := dl.Sub(now)
		if r := rem - deadlineMargin; r < wait {
			wait = r
		}
		if wait < minConnectionUpWait {
			wait = min(minConnectionUpWait, rem)
		}
	}
	if wait < floorConnectionUpWait {
		wait = floorConnectionUpWait
	}
	return wait.Truncate(time.Second)
}

// NMConnectionUp activates a connection, the nudge that recovers a wifi link
// NetworkManager has given up on.
func NMConnectionUp(ctx context.Context, connName string) error {
	return connectionUp(ctx, connName, "")
}

// NMConnectionUpAP activates a connection on one access point, given by its
// BSSID ("nmcli connection up NAME ap BSSID"). This applies to this activation
// only: the saved connection is not changed, so later reconnections may roam
// as usual.
func NMConnectionUpAP(ctx context.Context, connName, bssid string) error {
	return connectionUp(ctx, connName, bssid)
}

func connectionUp(ctx context.Context, connName, bssid string) error {
	args := connectionUpArgs(connName, bssid, connectionUpWait(ctx, time.Now()))
	out, err := exec.CommandContext(ctx, "nmcli", args...).CombinedOutput()
	if err != nil {
		what := strconv.Quote(connName)
		if bssid != "" {
			what += " ap " + bssid
		}
		return fmt.Errorf("nmcli connection up %s: %w: %s", what, err, out)
	}
	return nil
}

// connectionUpArgs builds nmcli's arguments. "id" makes sure a connection
// named like a keyword (or a UUID) is taken as a name.
func connectionUpArgs(connName, bssid string, wait time.Duration) []string {
	args := []string{"--wait", strconv.Itoa(int(wait.Seconds())), "connection", "up", "id", connName}
	if bssid != "" {
		args = append(args, "ap", bssid)
	}
	return args
}

// NMWifiDeviceState returns NetworkManager's numeric state for the first
// wireless interface (e.g. 30 disconnected, 50 configuring, 100 activated).
func NMWifiDeviceState(ctx context.Context) (int, error) {
	ifaces, err := WirelessInterfaces()
	if err != nil {
		return 0, err
	}
	if len(ifaces) == 0 {
		return 0, fmt.Errorf("no wireless interface")
	}
	out, err := exec.CommandContext(ctx, "nmcli", "-g", "GENERAL.STATE", "device", "show", ifaces[0]).Output()
	if err != nil {
		return 0, fmt.Errorf("nmcli device show %s: %w", ifaces[0], err)
	}
	return parseDeviceState(string(out))
}

// parseDeviceState reads the number from nmcli's "50 (connecting (configuring))".
func parseDeviceState(output string) (int, error) {
	s := strings.TrimSpace(output)
	if i := strings.IndexByte(s, ' '); i >= 0 {
		s = s[:i]
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("unexpected device state %q", strings.TrimSpace(output))
	}
	return n, nil
}
