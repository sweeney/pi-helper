package network

import (
	"context"
	"errors"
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
		return nil, errors.New("exit status 1")
	}
	return []byte(out), nil
}

func (f *fakeRunner) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestGetWifiSSID_PrefersIwgetid(t *testing.T) {
	f := &fakeRunner{reply: map[string]string{"iwgetid": "example.net\n", "wpa_cli": "ssid=other\n"}}
	m := NewMonitor(WithCommandRunner(f.run))
	if got := m.getWifiSSID("wlan0"); got != "example.net" {
		t.Fatalf("SSID = %q, want example.net", got)
	}
	if calls := f.called(); len(calls) != 1 || calls[0] != "iwgetid" {
		t.Errorf("calls = %v, want only iwgetid", calls)
	}
}

func TestGetWifiSSID_FallsBackToWpaCli(t *testing.T) {
	f := &fakeRunner{reply: map[string]string{"wpa_cli": "bssid=02:00:00:00:00:01\nssid=example.net\nid=0\n"}}
	m := NewMonitor(WithCommandRunner(f.run))
	if got := m.getWifiSSID("wlan0"); got != "example.net" {
		t.Fatalf("SSID = %q, want example.net", got)
	}
}

func TestGetWifiSSID_HungToolCannotHoldUpThePoll(t *testing.T) {
	// The field case: wpa_cli under PrivateTmp never gets its reply and waits
	// out its own 10 s timeout. With iwgetid also unavailable, the lookup
	// must still return within the bound, not after 10 s.
	f := &fakeRunner{hang: map[string]bool{"wpa_cli": true}}
	m := NewMonitor(WithCommandRunner(f.run))
	m.ssidTimeout = 50 * time.Millisecond

	start := time.Now()
	got := m.getWifiSSID("wlan0")
	elapsed := time.Since(start)

	if got != "" {
		t.Errorf("SSID = %q, want empty", got)
	}
	if elapsed > time.Second {
		t.Errorf("lookup took %v; a hung tool must be cut off at the timeout", elapsed)
	}
	if calls := f.called(); len(calls) != 2 {
		t.Errorf("calls = %v, want iwgetid then wpa_cli", calls)
	}
}

func TestGetWifiSSID_HungWpaCliIsNotReachedWhenIwgetidAnswers(t *testing.T) {
	f := &fakeRunner{reply: map[string]string{"iwgetid": "example.net"}, hang: map[string]bool{"wpa_cli": true}}
	m := NewMonitor(WithCommandRunner(f.run))
	start := time.Now()
	if got := m.getWifiSSID("wlan0"); got != "example.net" {
		t.Fatalf("SSID = %q, want example.net", got)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("lookup took %v; wpa_cli should not have been run", elapsed)
	}
}
