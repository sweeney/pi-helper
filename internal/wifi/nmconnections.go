package wifi

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// NMWifiConnections returns the names of NetworkManager connections whose type
// is "802-11-wireless". Returns nil (not an error) if nmcli is not installed.
func NMWifiConnections() ([]string, error) {
	// --terse gives machine-readable output: NAME:UUID:TYPE:DEVICE
	out, err := exec.Command("nmcli", "--terse", "--fields", "NAME,TYPE", "connection", "show").CombinedOutput()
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
func NMAutoconnectRetries(connName string) (int, error) {
	out, err := exec.Command("nmcli", "--terse", "--fields", "connection.autoconnect-retries",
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
func NMSetAutoconnectRetries(connName string, retries int) error {
	out, err := exec.Command("nmcli", "connection", "modify", connName,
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
func NMConnectionSSID(connName string) (string, error) {
	out, err := exec.Command("nmcli", "--terse", "--fields", "802-11-wireless.ssid",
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

// NMConnectionUp activates a connection, the nudge that recovers a wifi link
// NetworkManager has given up on.
func NMConnectionUp(ctx context.Context, connName string) error {
	out, err := exec.CommandContext(ctx, "nmcli", "connection", "up", connName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("nmcli connection up %q: %w: %s", connName, err, out)
	}
	return nil
}
