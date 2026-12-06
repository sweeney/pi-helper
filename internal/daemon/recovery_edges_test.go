package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/network"
)

var (
	onWifi     = network.State{Status: network.StatusConnected, Type: network.TypeWifi, WifiStatus: network.WifiStatusConnected}
	noWifiHW   = network.State{Status: network.StatusConnected, Type: network.TypeEthernet, WifiStatus: network.WifiStatusNoHardware}
	ethNoWifi  = ethernet // ethernet up, wifi present but disconnected
	failRecov  = func(context.Context) error { return errors.New("still down") }
	noSavedNM  = func(context.Context) ([]string, error) { return nil, nil }
	activating = func(context.Context) (int, error) { return 50, nil }
)

func TestRecovery_StaleResultDoesNotParkANewCycle(t *testing.T) {
	// attempt in flight -> wifi reconnects -> wifi drops again (new timer) ->
	// the old attempt reports "no saved connections". The new cycle must
	// keep its timer and not be parked.
	ctx := context.Background()
	d, logBuf := newTestDaemonWithLog(time.Hour, nil)
	defer d.stopRecoveryTimer()
	d.config.NMFuncs = &NMFuncs{WifiConnections: noSavedNM}
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline) // drop
	run, _ := d.beginRecovery(ctx)
	update(ctx, d, onWifi)  // back
	update(ctx, d, offline) // and dropped again: new cycle, new timer
	if d.wifiRecoveryTimer == nil {
		t.Fatal("the second drop should arm a timer")
	}

	err := run()
	if !errors.Is(err, ErrNoWifiConnections) {
		t.Fatalf("got %v", err)
	}
	if ch := d.finishRecovery(ctx, err); ch == nil {
		t.Fatal("a stale result stopped the new cycle's timer")
	}
	if d.recoveryParked {
		t.Error("a stale result parked the new cycle")
	}
	if !strings.Contains(logBuf.String(), "from an earlier recovery cycle") {
		t.Errorf("log should say the result was stale:\n%s", logBuf.String())
	}
}

func TestRecovery_StaleDeferralDoesNotCount(t *testing.T) {
	ctx := context.Background()
	d := newTestDaemon(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	nm := noNMFuncs()
	nm.WifiDeviceState = activating
	d.config.NMFuncs = nm
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	update(ctx, d, onWifi)
	update(ctx, d, offline)
	d.finishRecovery(ctx, run())
	if d.activatingDefers != 0 {
		t.Errorf("a stale deferral counted against the new cycle (%d)", d.activatingDefers)
	}
}

func TestRecovery_DropThroughNoHardwareKeepsRecovering(t *testing.T) {
	// A brcmfmac crash: wifi in use -> wlan0 gone -> wlan0 back, disconnected,
	// with ethernet up throughout. The link that was in use is recovered.
	ctx := context.Background()
	d := newTestDaemon(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	if ch := update(ctx, d, noWifiHW); ch != nil {
		t.Fatal("nothing to recover while there is no wifi hardware")
	}
	if ch := update(ctx, d, ethNoWifi); ch == nil {
		t.Fatal("wifi that was in use, back from no-hardware, should be recovered")
	}
	if !d.recoveryAfterDrop {
		t.Error("the cycle should count as a drop")
	}
}

func TestRecovery_IdleWifiThroughNoHardwareStaysIdle(t *testing.T) {
	ctx := context.Background()
	d := newTestDaemon(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusDisconnected

	update(ctx, d, ethNoWifi)
	update(ctx, d, noWifiHW)
	if ch := update(ctx, d, ethNoWifi); ch != nil {
		t.Error("idle wifi on an ethernet host should not be recovered after a no-hardware gap")
	}
}

func TestRecovery_EthernetCancelResetsTheWholeCycle(t *testing.T) {
	// boot offline -> parked (no saved connections) -> ethernet up ->
	// ethernet down: recovery is armed again, with no deferrals carried over.
	ctx := context.Background()
	d := newTestDaemon(time.Hour, nil)
	defer d.stopRecoveryTimer()
	d.config.NMFuncs = &NMFuncs{WifiConnections: noSavedNM}
	d.lastWifiStatus = network.WifiStatusDisconnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run())
	if !d.recoveryParked {
		t.Fatal("expected parked")
	}
	d.activatingDefers = 1

	update(ctx, d, ethNoWifi)
	if d.recoveryParked || d.activatingDefers != 0 {
		t.Errorf("ethernet cancel left parked=%v defers=%d", d.recoveryParked, d.activatingDefers)
	}
	if ch := update(ctx, d, offline); ch == nil {
		t.Error("going offline again should arm recovery")
	}
}

func TestRecovery_LiveStateWithEthernetSkipsBootOfflineAttempt(t *testing.T) {
	// The monitor dropped the update saying ethernet came up; the live state
	// says so. A boot-offline cycle must not nudge idle wifi.
	ctx := context.Background()
	d, logBuf := newTestDaemonWithLog(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusDisconnected
	update(ctx, d, offline)

	d.currentState = func() network.State { return ethNoWifi }
	run, next := d.beginRecovery(ctx)
	if run != nil {
		t.Fatal("an attempt ran although the host is online via ethernet")
	}
	if next != nil {
		t.Error("no timer should be armed")
	}
	if d.lastState.Type != network.TypeEthernet {
		t.Error("the live state should be published")
	}
	if !strings.Contains(logBuf.String(), "host online via ethernet, skipping recovery") {
		t.Errorf("log:\n%s", logBuf.String())
	}
}

func TestRecovery_LiveStateWithEthernetStillRecoversADrop(t *testing.T) {
	ctx := context.Background()
	d := newTestDaemon(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected
	update(ctx, d, offline) // a drop

	d.currentState = func() network.State { return ethNoWifi }
	if run, _ := d.beginRecovery(ctx); run == nil {
		t.Fatal("a dropped link should still be recovered with ethernet up")
	}
}

func TestRecovery_DeferredAttemptIsNotLoggedAsAnAttempt(t *testing.T) {
	ctx := context.Background()
	d, logBuf := newTestDaemonWithLog(time.Hour, failRecov)
	defer d.stopRecoveryTimer()
	nm := noNMFuncs()
	nm.WifiDeviceState = activating
	d.config.NMFuncs = nm
	d.lastWifiStatus = network.WifiStatusDisconnected
	update(ctx, d, offline)

	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run())
	if strings.Contains(logBuf.String(), "attempting recovery") {
		t.Errorf("a deferred attempt was logged as an attempt:\n%s", logBuf.String())
	}
	nm.WifiDeviceState = nil // NM done activating: the next one is real
	run, _ = d.beginRecovery(ctx)
	d.finishRecovery(ctx, run())
	if n := strings.Count(logBuf.String(), "attempting recovery (attempt 1)"); n != 1 {
		t.Errorf("attempt 1 logged %d times, want 1 (a custom RecoveryFunc is not \"via nmcli\"):\n%s", n, logBuf.String())
	}
}

func TestRecovery_MissedStatusChangeDoesNotPostponeADueAttempt(t *testing.T) {
	// The live state differs from lastState only in status (a missed
	// disconnected -> connecting update) and wifi is still down: the attempt
	// is due now, not after another full backoff period.
	for _, tc := range []struct {
		name string
		prev string
	}{
		{"after a drop", network.WifiStatusConnected},
		{"booted offline", network.WifiStatusDisconnected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := newTestDaemon(time.Hour, failRecov)
			defer d.stopRecoveryTimer()
			d.lastWifiStatus = tc.prev
			update(ctx, d, offline)

			d.currentState = func() network.State { return conning }
			run, next := d.beginRecovery(ctx)
			if run == nil {
				t.Fatal("the due attempt was skipped")
			}
			if next != nil || d.wifiRecoveryTimer != nil {
				t.Error("no timer should be left armed while the attempt runs")
			}
			if d.lastState.Status != network.StatusConnecting {
				t.Error("the live state should still be published")
			}
		})
	}
}
