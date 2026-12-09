package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/network"
)

const (
	apGood     = "02:00:00:00:00:01" // the AP the Pi works on
	apStronger = "02:00:00:00:00:02" // looks stronger, can't hold the Pi
	apNoHS     = "02:00:00:00:00:03" // fails the handshake from where the Pi is
	homeConn   = "netplan-wlan0-example.net"
)

func onAPState(bssid string) network.State {
	st := wifiUp
	st.WifiSSID, st.WifiBSSID = "example.net", bssid
	return st
}

// aimNM is a NetworkManager fake that records plain and aimed activations
// and plays back a sequence of device states.
type aimNM struct {
	mu      sync.Mutex
	conns   []string
	ssids   map[string]string
	upErr   map[string]error // by tryKey
	calls   []string
	states  []int // WifiDeviceState results, the last repeats
	noAimFn bool
}

// tryKey names a try in the fake's records: the connection, then " on " and
// the BSSID if aimed.
func tryKey(t upTry) string {
	if t.bssid == "" {
		return t.conn
	}
	return t.conn + " on " + t.bssid
}

func (n *aimNM) record(t upTry) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, tryKey(t))
	return n.upErr[tryKey(t)]
}

func (n *aimNM) funcs() *NMFuncs {
	f := &NMFuncs{
		WifiConnections: func(context.Context) ([]string, error) { return n.conns, nil },
		ConnectionSSID: func(_ context.Context, c string) (string, error) {
			return n.ssids[c], nil
		},
		ConnectionUp: func(_ context.Context, c string) error { return n.record(upTry{conn: c}) },
		ConnectionUpAP: func(_ context.Context, c, b string) error {
			return n.record(upTry{conn: c, bssid: b})
		},
		WifiDeviceState: func(context.Context) (int, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			if len(n.states) == 0 {
				return 30, nil
			}
			st := n.states[0]
			if len(n.states) > 1 {
				n.states = n.states[1:]
			}
			return st, nil
		},
	}
	if n.noAimFn {
		f.ConnectionUpAP = nil
	}
	return f
}

func newAimDaemon(t *testing.T, n *aimNM) (*Daemon, *fakeClock) {
	t.Helper()
	d, clk := newSettleDaemon(t, nil)
	d.config.NMFuncs = n.funcs()
	d.config.RecoveryTimeout = 2 * time.Minute
	old := addressPollInterval
	addressPollInterval = time.Millisecond
	t.Cleanup(func() { addressPollInterval = old })
	return d, clk
}

// runAttempt runs one recovery attempt to completion, as Run would.
func runAttempt(t *testing.T, ctx context.Context, d *Daemon) error {
	t.Helper()
	run, _ := d.beginRecovery(ctx)
	if run == nil {
		t.Fatal("no attempt was made")
	}
	err := run()
	d.finishRecovery(ctx, err)
	return err
}

// TestAimedRecovery_ReplaysTheRoamOffAWorkingAP replays a field outage: hours
// on the AP that works, then wpa_supplicant roamed to a stronger-looking AP
// (auth timed out), the good AP rejected it, a third AP failed the handshake
// (associated for a moment, read as connected), and later the stronger AP
// took it for 34 s and dropped it. Recovery must aim at the good AP, and the
// brief stays on the others must not replace it.
func TestAimedRecovery_ReplaysTheRoamOffAWorkingAP(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{homeConn}, ssids: map[string]string{homeConn: "example.net"}}
	d, clk := newAimDaemon(t, n)
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, onAPState(apGood))
	clk.advance(3 * time.Hour)
	update(ctx, d, offline) // the roam attempt failed: off the good AP
	clk.advance(2 * time.Second)
	update(ctx, d, onAPState(apNoHS)) // a moment before the handshake failed
	clk.advance(300 * time.Millisecond)
	update(ctx, d, offline)
	clk.advance(2 * time.Minute)
	update(ctx, d, onAPState(apStronger)) // held it for 34 s
	clk.advance(34 * time.Second)
	update(ctx, d, offline)

	if got := d.preferredBSSID(); got != apGood {
		t.Fatalf("preferredBSSID() = %q, want the good AP %q", got, apGood)
	}
	if err := runAttempt(t, ctx, d); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	want := []string{homeConn + " on " + apGood}
	if !equalStrings(n.calls, want) {
		t.Errorf("activations = %v, want %v", n.calls, want)
	}
}

func TestAimedRecovery_FallsBackToAPlainActivation(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{
		conns: []string{homeConn, "Hotspot"},
		ssids: map[string]string{homeConn: "example.net", "Hotspot": "phone"},
		upErr: map[string]error{homeConn + " on " + apGood: errors.New("Error: no such AP")},
	}
	d, clk := newAimDaemon(t, n)
	d.lastWifiStatus = network.WifiStatusConnected
	update(ctx, d, onAPState(apGood))
	clk.advance(10 * time.Minute)
	update(ctx, d, offline)

	if err := runAttempt(t, ctx, d); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	want := []string{homeConn + " on " + apGood, homeConn}
	if !equalStrings(n.calls, want) {
		t.Errorf("activations = %v, want %v (aimed, then the same connection anywhere)", n.calls, want)
	}
}

func TestAimedRecovery_NotAimedWithoutAStayLongEnough(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{homeConn}, ssids: map[string]string{homeConn: "example.net"}}
	d, clk := newAimDaemon(t, n)
	d.lastWifiStatus = network.WifiStatusConnected
	update(ctx, d, onAPState(apStronger))
	clk.advance(stableBSSIDAfter - time.Second)
	update(ctx, d, offline)

	if got := d.preferredBSSID(); got != "" {
		t.Fatalf("preferredBSSID() = %q after a short stay, want none", got)
	}
	if err := runAttempt(t, ctx, d); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if !equalStrings(n.calls, []string{homeConn}) {
		t.Errorf("activations = %v, want one plain activation", n.calls)
	}
}

func TestAimedRecovery_OnlyForTheSameNetwork(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{
		conns: []string{homeConn, "netplan-wlan0-other"},
		ssids: map[string]string{homeConn: "example.net", "netplan-wlan0-other": "other"},
	}
	d, clk := newAimDaemon(t, n)
	d.lastWifiStatus = network.WifiStatusConnected
	update(ctx, d, onAPState(apGood))
	clk.advance(10 * time.Minute)
	other := onAPState(apStronger)
	other.WifiSSID = "other"
	update(ctx, d, other) // moved to another network: the good AP is not one of its APs
	clk.advance(time.Minute)
	update(ctx, d, offline)

	if got := d.preferredBSSID(); got != "" {
		t.Errorf("preferredBSSID() = %q, want none: the known-good AP belongs to another network", got)
	}
}

func TestAimedRecovery_SingleConnectionOfAnotherNetworkIsNotAimed(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{"netplan-wlan0-other"}, ssids: map[string]string{"netplan-wlan0-other": "other"}}
	d, _ := newAimDaemon(t, n)
	d.lastWifiSSID = "example.net"
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err != nil {
		t.Fatal(err)
	}
	if !equalStrings(n.calls, []string{"netplan-wlan0-other"}) {
		t.Errorf("activations = %v, want only the plain one", n.calls)
	}
}

func TestAimedRecovery_NoAimWithoutNMSupport(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{homeConn}, ssids: map[string]string{homeConn: "example.net"}, noAimFn: true}
	d, _ := newAimDaemon(t, n)
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err != nil {
		t.Fatal(err)
	}
	if !equalStrings(n.calls, []string{homeConn}) {
		t.Errorf("activations = %v, want only the plain one", n.calls)
	}
}

// TestAimedRecovery_WaitsForAnAddressRatherThanStartingOver: nmcli gave up
// waiting while NM was still getting an address (DHCP over a lossy link took
// a minute in the field). Starting the next candidate would throw that away.
func TestAimedRecovery_WaitsForAnAddressRatherThanStartingOver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n := &aimNM{
		conns:  []string{homeConn, "Hotspot"},
		ssids:  map[string]string{homeConn: "example.net", "Hotspot": "phone"},
		upErr:  map[string]error{homeConn + " on " + apGood: errors.New("Error: Timeout expired (45 seconds)")},
		states: []int{70, 70, 70, 80, 90, 100},
	}
	d, buf := newAimDaemonWithLog(t, n)
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !equalStrings(n.calls, []string{homeConn + " on " + apGood}) {
		t.Errorf("activations = %v, want only the aimed one: it got there", n.calls)
	}
	if !strings.Contains(buf.String(), "waiting for an address") {
		t.Errorf("log should say it is waiting for an address:\n%s", buf)
	}
}

// TestAimedRecovery_SecondariesIsStillWaitedOut: every activation passes
// through secondaries (90) on its way to activated, with its address already
// set. A poll that lands there must not start the next candidate.
func TestAimedRecovery_SecondariesIsStillWaitedOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n := &aimNM{
		conns:  []string{homeConn, "Hotspot"},
		ssids:  map[string]string{homeConn: "example.net", "Hotspot": "phone"},
		upErr:  map[string]error{homeConn + " on " + apGood: errors.New("timeout")},
		states: []int{90, 90, 100},
	}
	d, buf := newAimDaemonWithLog(t, n)
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !equalStrings(n.calls, []string{homeConn + " on " + apGood}) {
		t.Errorf("activations = %v, want only the aimed one", n.calls)
	}
	// Only the device state was seen, so the log must not claim which
	// connection or AP it came up on.
	if strings.Contains(buf.String(), "brought up connection") {
		t.Errorf("log credits the try with the connection:\n%s", buf)
	}
	if !strings.Contains(buf.String(), "came up while waiting for an address") {
		t.Errorf("log should say it came up while waiting:\n%s", buf)
	}
}

// TestAimedRecovery_LearnsTheAPItStartsOn: pi-helper (re)started while the
// Pi was on an AP, and it stayed there until the link dropped. Run takes the
// first state without applyState; it must still be learned.
func TestAimedRecovery_LearnsTheAPItStartsOn(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{homeConn}, ssids: map[string]string{homeConn: "example.net"}}
	d, clk := newAimDaemon(t, n)

	// As Run starts.
	d.lastState = onAPState(apGood)
	d.lastWifiStatus = d.lastState.WifiStatus
	d.noteInitialState()

	clk.advance(3 * time.Hour)
	update(ctx, d, offline)

	if d.lastWifiSSID != "example.net" {
		t.Errorf("lastWifiSSID = %q, want the network it started on", d.lastWifiSSID)
	}
	if got := d.preferredBSSID(); got != apGood {
		t.Fatalf("preferredBSSID() = %q, want the AP it started on, %q", got, apGood)
	}
	if err := runAttempt(t, ctx, d); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if want := []string{homeConn + " on " + apGood}; !equalStrings(n.calls, want) {
		t.Errorf("activations = %v, want %v", n.calls, want)
	}
}

func TestAimedRecovery_RoamIsLogged(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{conns: []string{homeConn}, ssids: map[string]string{homeConn: "example.net"}}
	d, buf := newAimDaemonWithLog(t, n)
	d.lastWifiStatus = network.WifiStatusConnected
	update(ctx, d, onAPState(apGood))
	update(ctx, d, onAPState(apStronger))
	if want := "bssid: " + apGood + " → " + apStronger; !strings.Contains(buf.String(), want) {
		t.Errorf("log should show the roam (%q):\n%s", want, buf)
	}
}

func TestAimedRecovery_MovesOnWhenTheActivationFailed(t *testing.T) {
	ctx := context.Background()
	n := &aimNM{
		conns:  []string{homeConn},
		ssids:  map[string]string{homeConn: "example.net"},
		upErr:  map[string]error{homeConn + " on " + apGood: errors.New("timeout")},
		states: []int{30},
	}
	d, _ := newAimDaemon(t, n)
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err != nil {
		t.Fatal(err)
	}
	if !equalStrings(n.calls, []string{homeConn + " on " + apGood, homeConn}) {
		t.Errorf("activations = %v, want the plain one after the aimed one failed", n.calls)
	}
}

func TestAimedRecovery_AddressWaitEndsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	n := &aimNM{
		conns:  []string{homeConn},
		ssids:  map[string]string{homeConn: "example.net"},
		upErr:  map[string]error{homeConn + " on " + apGood: errors.New("timeout"), homeConn: errors.New("timeout")},
		states: []int{70},
	}
	d, _ := newAimDaemon(t, n)
	start := time.Now()
	if err := d.recoverWifiPreferring(ctx, "example.net", apGood); err == nil {
		t.Fatal("want an error: it never got an address")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("took %v; the wait must end with the attempt's deadline", el)
	}
}

func newAimDaemonWithLog(t *testing.T, n *aimNM) (*Daemon, *strings.Builder) {
	t.Helper()
	d, _ := newAimDaemon(t, n)
	var b strings.Builder
	d.logger.SetOutput(&b)
	return d, &b
}
