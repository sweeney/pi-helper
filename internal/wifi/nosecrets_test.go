package wifi

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestNoSecretsFailure(t *testing.T) {
	tests := []struct {
		name string
		code int
		out  string
		want bool
	}{
		{"nmcli's own message", 4, "Passwords or encryption keys are required to access the wireless network 'example.net'.\n", true},
		{"NM's no-secrets reason", 4, "Error: Connection activation failed: Secrets were required, but not provided\n", true},
		{"exit 4 for another reason", 4, "Error: Connection activation failed: No network with SSID 'example.net' found\n", false},
		{"exit 4, DHCP timeout", 4, "Error: Connection activation failed: IP configuration could not be reserved (no available address, timeout, etc.)\n", false},
		{"timeout", 3, "Error: Timeout expired (45 seconds)\n", false},
		{"secrets text, other exit", 1, "Secrets were required, but not provided\n", false},
	}
	for _, tt := range tests {
		if got := noSecretsFailure(tt.code, tt.out); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestGaveUpNoSecrets(t *testing.T) {
	const (
		needAuthFailed = "<info>  device (wlan0): state change: need-auth -> failed (reason 'no-secrets', managed-type: 'full')"
		toDisconnected = "<info>  device (wlan0): state change: failed -> disconnected (reason 'none', managed-type: 'full')"
		toPrepare      = "<info>  device (wlan0): state change: disconnected -> prepare (reason 'none', managed-type: 'full')"
		ssidNotFound   = "<info>  device (wlan0): state change: config -> failed (reason 'ssid-not-found', managed-type: 'full')"
		activated      = "<info>  device (wlan0): state change: secondaries -> activated (reason 'none', managed-type: 'full')"
		otherIface     = "<info>  device (wlan1): state change: disconnected -> prepare (reason 'none', managed-type: 'full')"
	)
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"nothing logged", nil, false},
		{"failed with no-secrets", []string{needAuthFailed, toDisconnected}, true},
		{"before the move to disconnected", []string{needAuthFailed}, true},
		{"a new activation since", []string{needAuthFailed, toDisconnected, toPrepare}, false},
		{"recovered, then failed again", []string{needAuthFailed, toDisconnected, toPrepare, activated, needAuthFailed, toDisconnected}, true},
		{"failed for another reason", []string{ssidNotFound, toDisconnected}, false},
		{"another reason after no-secrets", []string{needAuthFailed, toDisconnected, toPrepare, ssidNotFound, toDisconnected}, false},
		{"another interface is ignored", []string{needAuthFailed, toDisconnected, otherIface}, true},
		{"unrelated lines", []string{"<info>  manager: NetworkManager state is now CONNECTED_LOCAL"}, false},
	}
	for _, tt := range tests {
		if got := gaveUpNoSecrets(strings.Join(tt.lines, "\n"), "wlan0"); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestGaveUpNoSecrets_FieldLog reads NetworkManager's lines from a real
// outage (scrubbed; shared with the daemon's replay test). When pi-helper saw
// the link drop, NM had already failed with no-secrets; once recovery's
// "connection up" started an activation, it no longer had.
func TestGaveUpNoSecrets_FieldLog(t *testing.T) {
	f, err := os.Open("../daemon/testdata/stranded-after-failed-recovery.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var nm []struct {
		t   float64
		msg string
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var l struct {
			T   float64 `json:"t"`
			Src string  `json:"src"`
			Msg string  `json:"msg"`
		}
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		if l.Src == "NetworkManager" {
			nm = append(nm, struct {
				t   float64
				msg string
			}{l.T, l.Msg})
		}
	}
	upTo := func(at float64) string {
		var b strings.Builder
		for _, l := range nm {
			if l.t <= at {
				b.WriteString(l.msg + "\n")
			}
		}
		return b.String()
	}
	if !gaveUpNoSecrets(upTo(6.1), "wlan0") {
		t.Error("at the drop (t=6.1s): want given up")
	}
	if gaveUpNoSecrets(upTo(66.6), "wlan0") {
		t.Error("after recovery started an activation (t=66.6s): want not given up")
	}
}
