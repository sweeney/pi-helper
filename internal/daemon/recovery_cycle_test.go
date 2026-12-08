package daemon

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/network"
)

var (
	offline  = network.State{Status: network.StatusDisconnected, WifiStatus: network.WifiStatusDisconnected}
	conning  = network.State{Status: network.StatusConnecting, WifiStatus: network.WifiStatusDisconnected}
	ethernet = network.State{Status: network.StatusConnected, Type: network.TypeEthernet, WifiStatus: network.WifiStatusDisconnected}
)

// update feeds a state update the way Run does.
// update delivers a state update the way Run does.
func update(ctx context.Context, d *Daemon, st network.State) <-chan time.Time {
	return d.onStateUpdate(ctx, st)
}

func TestRecovery_InFlightUpdateKeepsDroppedLinkRecovering(t *testing.T) {
	// A wifi link that was in use and dropped must keep being retried even if
	// ethernet comes up, also when a state update arrives while an attempt
	// is running.
	ctx := context.Background()
	d := newTestDaemon(time.Hour, func(context.Context) error { return errors.New("x") })
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline) // drop
	run, _ := d.beginRecovery(ctx)
	if run == nil {
		t.Fatal("expected an attempt")
	}
	if ch := update(ctx, d, conning); ch != nil {
		t.Error("no timer should be armed while an attempt is in flight")
	}
	if !d.recoveryAfterDrop {
		t.Fatal("an update during the attempt cleared recoveryAfterDrop")
	}
	if ch := d.finishRecovery(ctx, run()); ch == nil {
		t.Fatal("expected the next attempt to be armed after the failure")
	}
	if ch := update(ctx, d, ethernet); ch == nil {
		t.Fatal("ethernet coming up cancelled recovery of a wifi link that dropped")
	}
}

func TestRecovery_OfflineAtBootStillCancelledByEthernet(t *testing.T) {
	// The other side of the same rule: wifi that was never up, on a host that
	// booted offline, is left alone once ethernet arrives.
	ctx := context.Background()
	d := newTestDaemon(time.Hour, func(context.Context) error { return errors.New("x") })
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusDisconnected

	if ch := update(ctx, d, offline); ch == nil {
		t.Fatal("expected recovery armed for a host with no network")
	}
	run, _ := d.beginRecovery(ctx)
	update(ctx, d, conning)
	d.finishRecovery(ctx, run())
	if ch := update(ctx, d, ethernet); ch != nil {
		t.Error("idle wifi on a host now on ethernet should not be recovered")
	}
}

func TestRecovery_NoSavedConnectionsParks(t *testing.T) {
	ctx := context.Background()
	d, logBuf := newTestDaemonWithLog(time.Hour, nil)
	defer d.stopRecoveryTimer()
	d.config.NMFuncs = &NMFuncs{WifiConnections: func(context.Context) ([]string, error) { return nil, nil }}
	d.lastWifiStatus = network.WifiStatusDisconnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	err := run()
	if !errors.Is(err, ErrNoWifiConnections) {
		t.Fatalf("got %v, want ErrNoWifiConnections", err)
	}
	if ch := d.finishRecovery(ctx, err); ch != nil {
		t.Error("with nothing to bring up, recovery should stop")
	}
	if !strings.Contains(logBuf.String(), "not retrying until wifi changes") {
		t.Errorf("log should say recovery stopped:\n%s", logBuf.String())
	}
	if ch := update(ctx, d, conning); ch != nil {
		t.Error("an unrelated update re-armed recovery while parked")
	}

	// Wifi coming up and dropping again starts a fresh cycle.
	update(ctx, d, network.State{Status: network.StatusConnected, Type: network.TypeWifi, WifiStatus: network.WifiStatusConnected})
	if ch := update(ctx, d, offline); ch == nil {
		t.Error("a new drop should arm recovery again")
	}
}

func TestRecovery_DefersWhileNMIsActivating(t *testing.T) {
	ctx := context.Background()
	var ups atomic.Int32
	d, logBuf := newTestDaemonWithLog(time.Hour, func(context.Context) error {
		ups.Add(1)
		return errors.New("still down")
	})
	defer d.stopRecoveryTimer()
	d.config.WifiRecoveryMax = 10 * time.Hour
	nm := noNMFuncs()
	nm.WifiDeviceState = func(context.Context) (int, error) { return 50, nil } // configuring
	d.config.NMFuncs = nm
	d.lastWifiStatus = network.WifiStatusDisconnected
	update(ctx, d, offline)

	for i := 1; i <= maxActivatingDeferrals; i++ {
		run, _ := d.beginRecovery(ctx)
		err := run()
		if !errors.Is(err, errNMActivating) {
			t.Fatalf("deferral %d: got %v", i, err)
		}
		if ch := d.finishRecovery(ctx, err); ch == nil {
			t.Fatalf("deferral %d: expected a re-armed timer", i)
		}
		if d.recoveryAttempts != 0 {
			t.Errorf("deferral %d: a deferral counted as an attempt (%d)", i, d.recoveryAttempts)
		}
	}
	if ups.Load() != 0 {
		t.Fatal("connection up ran while NM was activating")
	}
	if !strings.Contains(logBuf.String(), "deferring recovery") {
		t.Errorf("log should mention deferring:\n%s", logBuf.String())
	}

	// The cap: after maxActivatingDeferrals, the nudge happens anyway.
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run())
	if ups.Load() != 1 {
		t.Errorf("after %d deferrals the attempt should run, ran %d", maxActivatingDeferrals, ups.Load())
	}
}

func TestRecovery_NeedAuthIsNotDeferred(t *testing.T) {
	// need-auth (60) is how a handshake timeout becomes a no-secrets failure
	// on these Pis: exactly the state recovery must break, not wait out.
	ctx := context.Background()
	var ups atomic.Int32
	d := newTestDaemon(time.Hour, func(context.Context) error { ups.Add(1); return nil })
	defer d.stopRecoveryTimer()
	nm := noNMFuncs()
	nm.WifiDeviceState = func(context.Context) (int, error) { return 60, nil }
	d.config.NMFuncs = nm
	d.lastWifiStatus = network.WifiStatusDisconnected
	update(ctx, d, offline)

	run, _ := d.beginRecovery(ctx)
	if err := run(); err != nil || ups.Load() != 1 {
		t.Errorf("need-auth should not defer: err=%v, ups=%d", err, ups.Load())
	}
}

func TestRecovery_EachCandidateGetsAShareOfTheDeadline(t *testing.T) {
	var budgets []time.Duration
	nm := noNMFuncs()
	nm.WifiConnections = func(context.Context) ([]string, error) { return []string{"a", "b", "c"}, nil }
	nm.ConnectionUp = func(ctx context.Context, _ string) error {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("candidate ran without a deadline")
		}
		budgets = append(budgets, time.Until(dl))
		return errors.New("no")
	}
	d := newTestDaemon(time.Hour, nil)
	d.config.NMFuncs = nm

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := d.recoverWifiPreferring(ctx, ""); err == nil {
		t.Fatal("expected all candidates to fail")
	}
	if len(budgets) != 3 {
		t.Fatalf("all three candidates should get a turn, got %d", len(budgets))
	}
	// 90s over 3 candidates: about 30s for the first (each failed at once,
	// so the later ones inherit the unused time).
	if budgets[0] < 29*time.Second || budgets[0] > 30*time.Second {
		t.Errorf("first candidate's budget = %v, want about 30s", budgets[0])
	}
}

func TestConfigValidate(t *testing.T) {
	ok := DefaultConfig()
	if err := ok.Validate(); err != nil {
		t.Fatalf("default config rejected: %v", err)
	}
	disabled := DefaultConfig()
	disabled.WifiRecoveryDelay = 0
	if err := disabled.Validate(); err != nil {
		t.Errorf("delay 0 (disabled) rejected: %v", err)
	}
	bad := map[string]func(*Config){
		"negative delay": func(c *Config) { c.WifiRecoveryDelay = -time.Second },
		"zero max delay": func(c *Config) { c.WifiRecoveryMax = 0 },
		"negative max":   func(c *Config) { c.WifiRecoveryMax = -time.Minute },
		"zero timeout":   func(c *Config) { c.RecoveryTimeout = 0 },
		"zero poll":      func(c *Config) { c.PollInterval = 0 },
	}
	for name, mutate := range bad {
		c := DefaultConfig()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
