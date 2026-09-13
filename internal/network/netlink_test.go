package network

import (
	"testing"
)

func TestNetlinkHelperFunctions(t *testing.T) {
	// Test isWifiInterface
	wifiTests := []struct {
		name string
		want bool
	}{
		{"wlan0", true},
		{"wlan1", true},
		{"wlp2s0", true},
		{"wlp3s0b1", true},
		{"eth0", false},
		{"enp0s3", false},
		{"lo", false},
	}

	for _, tt := range wifiTests {
		if got := isWifiInterface(tt.name); got != tt.want {
			t.Errorf("isWifiInterface(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}

	// Test isEthernetInterface
	ethTests := []struct {
		name string
		want bool
	}{
		{"eth0", true},
		{"enp0s3", true},
		{"eno1", true},
		{"ens33", true},
		{"wlan0", false},
		{"lo", false},
	}

	for _, tt := range ethTests {
		if got := isEthernetInterface(tt.name); got != tt.want {
			t.Errorf("isEthernetInterface(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIsVirtualInterface(t *testing.T) {
	tests := []struct {
		name  string
		iface string
		want  bool
	}{
		// Loopback
		{"loopback", "lo", true},

		// Tunnel and VPN devices: these stay UP with an address when the real
		// link drops, which is exactly why they must never be primary.
		{"tailscale", "tailscale0", true},
		{"wireguard", "wg0", true},
		{"tun device", "tun0", true},
		{"tap device", "tap0", true},
		{"zerotier", "ztabcdef12", true},

		// Container and virtualisation plumbing
		{"docker bridge", "docker0", true},
		{"veth pair", "veth1a2b3c", true},
		{"docker user bridge", "br-1a2b3c4d", true},
		{"libvirt bridge", "virbr0", true},

		// Real interfaces must not be skipped
		{"wifi", "wlan0", false},
		{"wifi predictable", "wlp2s0", false},
		{"ethernet", "eth0", false},
		{"ethernet predictable", "enp0s3", false},
		{"onboard ethernet", "eno1", false},
		{"usb ethernet", "enx001122334455", false},
		{"usb gadget", "usb0", false},

		// Names that merely start with similar letters must not be caught
		{"loopback-like name is not lo", "lo0", false},
		{"empty name", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVirtualInterface(tt.iface); got != tt.want {
				t.Errorf("isVirtualInterface(%q) = %v, want %v", tt.iface, got, tt.want)
			}
		})
	}
}
