package network

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner answers SSID lookups from a table and records the calls.
type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	// reply maps a command name to its output; a missing name fails, and
	// hang makes the command block until its context is done.
	reply map[string]string
	hang  map[string]bool
}

func (f *fakeRunner) run(ctx context.Context, name string, _ ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.mu.Unlock()
	if f.hang[name] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	out, ok := f.reply[name]
	if !ok {
		return nil, exec.ErrNotFound
	}
	return []byte(out), nil
}

func (f *fakeRunner) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

const iwLinkUp = "Connected to 02:00:00:00:00:01 (on wlan0)\n\tSSID: example.net\n\tfreq: 2437\n\tsignal: -67 dBm\n"

func newSSIDMonitor(f *fakeRunner) (*Monitor, *bytes.Buffer) {
	var buf bytes.Buffer
	m := NewMonitor(WithCommandRunner(f.run), WithLogger(log.New(&buf, "", 0)))
	return m, &buf
}

func TestParseIwLinkSSID(t *testing.T) {
	for _, tt := range []struct{ name, out, want string }{
		{"connected", iwLinkUp, "example.net"},
		{"not connected", "Not connected.\n", ""},
		{"spaces in SSID", "Connected to 02:00:00:00:00:01 (on wlan0)\n\tSSID: my home net\n", "my home net"},
		{"empty", "", ""},
		// iw escapes the SSID; see unescapeIwSSID.
		{"UTF-8", "\tSSID: Caf\\xc3\\xa9\n", "Café"},
		{"backslash", "\tSSID: a\\x5cb\n", `a\b`},
		{"leading space", "\tSSID: \\x20lead\n", " lead"},
		{"trailing space", "\tSSID: trail\\x20\n", "trail "},
		{"inner space kept", "\tSSID: a b\n", "a b"},
		{"bad escape is literal", "\tSSID: a\\xZZ\n", `a\xZZ`},
		{"short escape is literal", "\tSSID: a\\x4\n", `a\x4`},
		{"CRLF", "\tSSID: example.net\r\n", "example.net"},
	} {
		if got := parseIwLinkSSID(tt.out); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestGetWifiSSID_PrefersIw(t *testing.T) {
	f := &fakeRunner{reply: map[string]string{"iw": iwLinkUp, "iwgetid": "other\n"}}
	m, _ := newSSIDMonitor(f)
	if got := m.getWifiSSID("wlan0"); got != "example.net" {
		t.Fatalf("SSID = %q, want example.net", got)
	}
	if calls := f.called(); len(calls) != 1 || calls[0] != "iw" {
		t.Errorf("calls = %v, want only iw", calls)
	}
}

func TestGetWifiSSID_FallsBackToIwgetid(t *testing.T) {
	f := &fakeRunner{reply: map[string]string{"iwgetid": "example.net\n"}}
	m, _ := newSSIDMonitor(f)
	if got := m.getWifiSSID("wlan0"); got != "example.net" {
		t.Fatalf("SSID = %q, want example.net", got)
	}
}

func TestGetWifiSSID_NeverRunsWpaCli(t *testing.T) {
	// Under the shipped unit's PrivateTmp, wpa_cli can only time out.
	f := &fakeRunner{}
	m, _ := newSSIDMonitor(f)
	m.getWifiSSID("wlan0")
	for _, c := range f.called() {
		if c == "wpa_cli" {
			t.Fatal("wpa_cli was run")
		}
	}
}

func TestGetWifiSSID_HungToolCannotHoldUpThePoll(t *testing.T) {
	// A lookup that never answers (as wpa_cli did, for 10 s) must be cut off
	// at the bound, and the next tool still tried.
	f := &fakeRunner{hang: map[string]bool{"iw": true}, reply: map[string]string{"iwgetid": "example.net"}}
	m, _ := newSSIDMonitor(f)
	m.ssidTimeout = 50 * time.Millisecond

	start := time.Now()
	got := m.getWifiSSID("wlan0")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("lookup took %v; a hung tool must be cut off at the timeout", elapsed)
	}
	if got != "example.net" {
		t.Errorf("SSID = %q, want the fallback's example.net", got)
	}
}

func TestGetWifiSSID_ShutdownCancelsALookup(t *testing.T) {
	f := &fakeRunner{hang: map[string]bool{"iw": true, "iwgetid": true}}
	m, _ := newSSIDMonitor(f)
	ctx, cancel := context.WithCancel(context.Background())
	m.runCtx = ctx
	cancel()

	start := time.Now()
	m.getWifiSSID("wlan0")
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("lookup took %v after shutdown; it should return at once", elapsed)
	}
}

func TestGetWifiSSID_FailureIsLoggedOnce(t *testing.T) {
	// A host without iw or iwgetid must say so in the normal log, once, not
	// silently publish an empty SSID.
	f := &fakeRunner{}
	m, buf := newSSIDMonitor(f)
	for i := 0; i < 3; i++ {
		m.getWifiSSID("wlan0")
	}
	if n := strings.Count(buf.String(), "can't read the wifi SSID"); n != 1 {
		t.Fatalf("warning logged %d times, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "iw:") || !strings.Contains(buf.String(), "iwgetid:") {
		t.Errorf("warning should name both tools:\n%s", buf.String())
	}

	// After a success, a later failure is reported again.
	f.reply = map[string]string{"iw": iwLinkUp}
	m.getWifiSSID("wlan0")
	f.reply = nil
	m.getWifiSSID("wlan0")
	if n := strings.Count(buf.String(), "can't read the wifi SSID"); n != 2 {
		t.Errorf("warning logged %d times after a success and a new failure, want 2", n)
	}
}

func TestExecRunner_HonoursTheTimeout(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := execRunner(ctx, "sleep", "5")
	if err == nil {
		t.Fatal("expected an error from a killed command")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v; the command should be killed at the deadline", elapsed)
	}
}

func TestParseIwgetidSSID_KeepsEdgeSpaces(t *testing.T) {
	// iwgetid -r prints the raw SSID; only the newline is not part of it.
	if got := parseIwgetidSSID(" lead\n"); got != " lead" {
		t.Errorf("got %q, want %q", got, " lead")
	}
}

func TestGetWifiSSID_NoWarningOnShutdown(t *testing.T) {
	// A lookup cancelled by shutdown is not a broken tool.
	f := &fakeRunner{hang: map[string]bool{"iw": true, "iwgetid": true}}
	m, buf := newSSIDMonitor(f)
	ctx, cancel := context.WithCancel(context.Background())
	m.runCtx = ctx
	cancel()
	m.getWifiSSID("wlan0")
	if strings.Contains(buf.String(), "can't read the wifi SSID") {
		t.Errorf("warned on shutdown:\n%s", buf.String())
	}
}

func TestParseIwLinkBSSID(t *testing.T) {
	tests := []struct {
		name, out, ssid, bssid string
	}{
		{"associated", iwLinkUp, "example.net", "02:00:00:00:00:01"},
		{"upper case is lowered", "Connected to 02:00:00:00:0A:BF (on wlan0)\n\tSSID: example.net\n", "example.net", "02:00:00:00:0a:bf"},
		{"not connected", "Not connected.\n", "", ""},
		{"no SSID line means no link", "Connected to 02:00:00:00:00:01 (on wlan0)\n", "", ""},
		{"not a MAC", "Connected to something (on wlan0)\n\tSSID: example.net\n", "example.net", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ssid, bssid := parseIwLink(tt.out)
			if ssid != tt.ssid || bssid != tt.bssid {
				t.Errorf("parseIwLink() = %q, %q; want %q, %q", ssid, bssid, tt.ssid, tt.bssid)
			}
		})
	}
}

func TestGetWifiLink_BSSIDFromIwOnly(t *testing.T) {
	m := NewMonitor()
	m.runCmd = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "iw" {
			return []byte(iwLinkUp), nil
		}
		t.Fatalf("unexpected %s", name)
		return nil, nil
	}
	if ssid, bssid := m.getWifiLink("wlan0"); ssid != "example.net" || bssid != "02:00:00:00:00:01" {
		t.Errorf("getWifiLink() = %q, %q", ssid, bssid)
	}
	m.runCmd = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "iw" {
			return nil, errors.New("iw: not found")
		}
		return []byte("example.net\n"), nil
	}
	if ssid, bssid := m.getWifiLink("wlan0"); ssid != "example.net" || bssid != "" {
		t.Errorf("iwgetid fallback: getWifiLink() = %q, %q; want the SSID and no BSSID", ssid, bssid)
	}
}
