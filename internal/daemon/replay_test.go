package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/network"
)

// fieldLine is one entry of a fixture: a real Pi's journal, scrubbed of
// identifiers (relative times, placeholder MACs, IPs, SSID and host names).
type fieldLine struct {
	T   float64 `json:"t"`
	Src string  `json:"src"`
	Msg string  `json:"msg"`
}

func loadFieldFixture(t *testing.T, path string) []fieldLine {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	var lines []fieldLine
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var l fieldLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("fixture line: %v", err)
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// The monitor's own log line carries the full new state:
// "[network] state changed: connected/wifi → connected/ (wifi: connected → disconnected, ip: A → B)"
var monitorStateLine = regexp.MustCompile(`\[network\] state changed: \w*/\w* → (\w*)/(\w*) \(wifi: [\w-]+ → ([\w-]+), ip: \S* → (\S*)\)`)

// TestReplay_StrandedAfterFailedRecovery replays a real outage. On a marginal
// link, handshake timeouts made NetworkManager fail the connection with
// "no-secrets", which blocks its autoconnect. pi-helper's one-shot recovery
// rescued the Pi three times; the fourth attempt itself failed ("Secrets were
// required, but not provided") and the old daemon never tried again, leaving
// the Pi offline for five hours until it was power-cycled.
//
// The replay feeds the recorded state transitions and recovery outcomes, in
// order, through the daemon's recovery logic and checks that every recorded
// attempt would also have been made now, and that after the final failure
// another attempt is armed.
func TestReplay_StrandedAfterFailedRecovery(t *testing.T) {
	lines := loadFieldFixture(t, "testdata/stranded-after-failed-recovery.jsonl")

	// Timers never fire on their own here, and the attempt itself is a no-op:
	// each outcome is the one recorded on the Pi.
	d := newTestDaemon(time.Hour, func(context.Context) error { return nil })
	d.config.WifiRecoveryMax = 10 * time.Hour
	d.lastWifiStatus = network.WifiStatusConnected
	ctx := context.Background()
	// Replay on the fixture's own clock, so that how long a reconnection
	// lasted is what it was on the Pi.
	base := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	var at time.Time
	d.now = func() time.Time { return at }

	var (
		transitions, attempts, failures int
		pending                         func() error
	)
	for i, l := range lines {
		if l.Src != "pi-helper" {
			continue
		}
		at = base.Add(time.Duration(l.T * float64(time.Second)))
		if m := monitorStateLine.FindStringSubmatch(l.Msg); m != nil {
			st := network.State{Status: m[1], Type: m[2], WifiStatus: m[3], IP: m[4]}
			d.lastState = st
			d.handleWifiRecovery(ctx, st)
			transitions++
			continue
		}
		switch {
		case strings.Contains(l.Msg, "wifi: attempting recovery"):
			if d.wifiRecoveryTimer == nil {
				t.Fatalf("line %d (t=%.0fs): the Pi attempted recovery here, but no attempt is armed", i, l.T)
			}
			run, _ := d.beginRecovery(ctx)
			if run == nil {
				t.Fatalf("line %d: attempt skipped", i)
			}
			pending = run
			attempts++
		case strings.Contains(l.Msg, "wifi: recovery succeeded"), strings.Contains(l.Msg, "wifi: recovery failed"):
			if pending == nil {
				t.Fatalf("line %d: outcome with no attempt in flight", i)
			}
			pending() // the no-op RecoveryFunc; the outcome is the recorded one
			var err error
			if strings.Contains(l.Msg, "failed") {
				err = errors.New(l.Msg)
				failures++
			}
			d.finishRecovery(ctx, err)
			pending = nil
		}
	}
	defer d.stopRecoveryTimer()

	if transitions < 10 || attempts != 4 || failures != 1 {
		t.Fatalf("fixture not as expected: %d transitions, %d attempts, %d failures", transitions, attempts, failures)
	}
	if d.lastWifiStatus != network.WifiStatusDisconnected {
		t.Fatalf("fixture should end with wifi down, got %q", d.lastWifiStatus)
	}
	// The old daemon stopped here for five hours.
	if d.wifiRecoveryTimer == nil || !d.wantsRecovery() {
		t.Fatal("after the failed attempt, another recovery attempt must be armed")
	}
	if got := d.recoveryDelay(); got != 2*time.Hour {
		t.Errorf("next attempt should back off to twice the base delay, got %v", got)
	}
}

func TestReplay_FixtureIsScrubbed(t *testing.T) {
	// Guard against a real capture being committed unscrubbed: every field
	// fixture, here and in the repo's testdata/field if present.
	paths, err := filepath.Glob("testdata/*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	more, err := filepath.Glob("../../testdata/field/*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, more...)
	if len(paths) == 0 {
		t.Fatal("no fixtures found")
	}

	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range fixtureLeaks(string(raw)) {
			t.Errorf("%s: %s", filepath.Base(path), leak)
		}
	}
}

var (
	leakMAC = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
	leakIP  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// IPv6 written with "::", or in full (8 groups). Clock times (3 groups)
	// and MACs (6) can't match either form.
	leakIPv6 = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|(?:\b[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*)?::(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*)?`)
	// A date may run straight into an ISO "T", where \b doesn't match.
	leakDate = regexp.MustCompile(`\b20\d\d[-/]\d\d[-/]\d\d(?:\b|T)|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [ 0-3]\d \d\d:\d\d:\d\d\b`)
)

// fixtureLeaks lists identifier-shaped strings in a fixture that fall outside
// the scrubber's placeholder ranges.
func fixtureLeaks(raw string) []string {
	var leaks []string
	for _, m := range leakMAC.FindAllString(raw, -1) {
		if !strings.HasPrefix(m, "02:00:00:00:00:") && m != "00:00:00:00:00:00" {
			leaks = append(leaks, "unscrubbed MAC address "+m)
		}
	}
	for _, m := range leakIP.FindAllString(raw, -1) {
		if !strings.HasPrefix(m, "192.0.2.") && !strings.HasPrefix(m, "100.64.0.") && m != "0.0.0.0" {
			leaks = append(leaks, "unscrubbed IP address "+m)
		}
	}
	for _, m := range leakIPv6.FindAllString(raw, -1) {
		if m != "::" && !strings.HasPrefix(strings.ToLower(m), "2001:db8:") {
			leaks = append(leaks, "unscrubbed IPv6 address "+m)
		}
	}
	for _, m := range leakDate.FindAllString(raw, -1) {
		leaks = append(leaks, "absolute date "+m)
	}
	return leaks
}

func TestFixtureLeaks(t *testing.T) {
	leaky := []string{
		"bssid=d8:3a:dd:12:34:56",
		"client-id d8-3a-dd-12-34-56",
		"ip: 10.1.2.93",
		"inet6 fe80::ba27:ebff:fe12:3456",
		"2a02:c7c:1234:5678:9abc:def0:1234:5678",
		"[pi-helper] 2026/01/02 16:54:45 wifi: x",
		"stamp 2026-01-02T22:27:20",
		"Dec  6 22:27:20 host wpa_supplicant",
	}
	for _, s := range leaky {
		if len(fixtureLeaks(s)) == 0 {
			t.Errorf("not flagged: %q", s)
		}
	}
	clean := []string{
		"bssid=02:00:00:00:00:01 reason=15",
		"bssid=00:00:00:00:00:00 status_code=16",
		"ip: 192.0.2.7 via 100.64.0.1",
		"addr 2001:db8::1",
		"t=16:54:38 elapsed 00:01:02",
		"CTRL-EVENT-REGDOM-CHANGE init=CORE type=WORLD",
	}
	for _, s := range clean {
		if l := fixtureLeaks(s); len(l) != 0 {
			t.Errorf("false positive on %q: %v", s, l)
		}
	}
}
