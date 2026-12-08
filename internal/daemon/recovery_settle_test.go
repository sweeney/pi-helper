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

var wifiUp = network.State{Status: network.StatusConnected, Type: network.TypeWifi, WifiStatus: network.WifiStatusConnected, IP: "192.0.2.10"}

// fakeClock is a settable clock for the daemon's now.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time            { return c.t }
func (c *fakeClock) advance(dur time.Duration) { c.t = c.t.Add(dur) }

func newSettleDaemon(t *testing.T, recover func(context.Context) error) (*Daemon, *fakeClock) {
	t.Helper()
	d, buf := newTestDaemonWithLog(time.Minute, recover)
	d.config.WifiRecoveryMax = 10 * time.Minute
	clk := &fakeClock{t: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	d.now = clk.now
	t.Cleanup(d.stopRecoveryTimer)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("daemon log:\n%s", buf.String())
		}
	})
	return d, clk
}

// TestRecovery_FlickerResumesTheCycle replays issue #7: while NetworkManager
// has given up, the link reads as connected for a moment several times. Each
// flicker used to restart the 60 s countdown, so the first attempt ran 19 s
// late. The cycle must instead keep its original due time.
func TestRecovery_FlickerResumesTheCycle(t *testing.T) {
	ctx := context.Background()
	d, clk := newSettleDaemon(t, nil)
	d.lastWifiStatus = network.WifiStatusConnected
	start := clk.t

	update(ctx, d, offline) // t+0: dropped
	wantDue := start.Add(time.Minute)
	if !d.recoveryDue.Equal(wantDue) {
		t.Fatalf("first attempt due %v, want %v", d.recoveryDue, wantDue)
	}

	for _, at := range []time.Duration{15 * time.Second, 16 * time.Second, 19 * time.Second} {
		clk.t = start.Add(at)
		if ch := update(ctx, d, wifiUp); ch != nil {
			t.Fatalf("t+%v: a reconnection should cancel the timer", at)
		}
		if ch := update(ctx, d, offline); ch == nil {
			t.Fatalf("t+%v: the drop after a flicker armed nothing", at)
		}
		if !d.recoveryDue.Equal(wantDue) {
			t.Fatalf("t+%v: next attempt due %v, want the original %v", at, d.recoveryDue.Sub(start), wantDue.Sub(start))
		}
	}
}

// TestRecovery_FlickerKeepsTheAttemptCount checks a cycle that has already
// made attempts resumes with its backoff, not from the first delay.
func TestRecovery_FlickerKeepsTheAttemptCount(t *testing.T) {
	ctx := context.Background()
	d, clk := newSettleDaemon(t, func(context.Context) error { return errors.New("no AP") })
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	for i := 0; i < 2; i++ {
		run, _ := d.beginRecovery(ctx)
		d.finishRecovery(ctx, run())
	}
	if d.recoveryAttempts != 2 {
		t.Fatalf("attempts = %d, want 2", d.recoveryAttempts)
	}
	due := d.recoveryDue

	clk.advance(5 * time.Second)
	update(ctx, d, wifiUp)
	update(ctx, d, offline)

	if d.recoveryAttempts != 2 {
		t.Errorf("attempts after a flicker = %d, want 2", d.recoveryAttempts)
	}
	if !d.recoveryDue.Equal(due) {
		t.Errorf("next attempt due moved from %v to %v", due, d.recoveryDue)
	}
}

// TestRecovery_LastingReconnectionEndsTheCycle: a reconnection that outlasts
// the settle window is real, and the next drop starts afresh.
func TestRecovery_LastingReconnectionEndsTheCycle(t *testing.T) {
	ctx := context.Background()
	d, buf := newTestDaemonWithLog(time.Minute, nil)
	d.config.WifiRecoveryMax = 10 * time.Minute
	clk := &fakeClock{t: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	d.now = clk.now
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	clk.advance(15 * time.Second)
	update(ctx, d, wifiUp)
	clk.advance(reconnectSettle + time.Second)
	update(ctx, d, offline)

	if want := clk.t.Add(time.Minute); !d.recoveryDue.Equal(want) {
		t.Errorf("next attempt due %v after now, want a fresh %v", d.recoveryDue.Sub(clk.t), time.Minute)
	}
	if strings.Contains(buf.String(), "resuming recovery") {
		t.Errorf("a lasting reconnection should not resume the old cycle:\n%s", buf.String())
	}
}

// TestRecovery_OverdueFlickerAttemptsAtOnce: if the attempt fell due during
// the flicker, it runs straight away rather than after another full delay.
func TestRecovery_OverdueFlickerAttemptsAtOnce(t *testing.T) {
	ctx := context.Background()
	d, buf := newTestDaemonWithLog(50*time.Millisecond, nil)
	d.config.WifiRecoveryMax = time.Minute
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	time.Sleep(100 * time.Millisecond) // past the due time, while "connected"
	update(ctx, d, wifiUp)
	ch := update(ctx, d, offline)
	if ch == nil {
		t.Fatal("nothing armed after the flicker")
	}
	select {
	case <-ch:
	case <-time.After(20 * time.Millisecond):
		t.Fatalf("an overdue attempt should fire at once\n%s", buf.String())
	}
}

// TestRecovery_SettleDoesNotSurviveOtherCycleEnds: the wifi device
// vanishing ends the cycle for real, so the drop that follows its return must
// start a fresh cycle rather than resume the one a reconnection held.
func TestRecovery_SettleDoesNotSurviveOtherCycleEnds(t *testing.T) {
	ctx := context.Background()
	d, buf := newTestDaemonWithLog(time.Minute, func(context.Context) error { return errors.New("no AP") })
	d.config.WifiRecoveryMax = 10 * time.Minute
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run()) // one failed attempt: backoff now 2m
	update(ctx, d, wifiUp)       // held
	update(ctx, d, network.State{Status: network.StatusDisconnected, WifiStatus: network.WifiStatusNoHardware})
	update(ctx, d, offline) // device back, still down: a drop

	if d.recoveryAttempts != 0 {
		t.Errorf("attempts = %d, want a fresh cycle", d.recoveryAttempts)
	}
	if strings.Contains(buf.String(), "resuming recovery") {
		t.Errorf("resumed a cycle that the device vanishing had ended:\n%s", buf.String())
	}
}

// liveState is a currentState the test can change.
type liveState struct {
	mu sync.Mutex
	st network.State
}

func (l *liveState) get() network.State   { l.mu.Lock(); defer l.mu.Unlock(); return l.st }
func (l *liveState) set(st network.State) { l.mu.Lock(); l.st = st; l.mu.Unlock() }

// TestRecovery_SuccessSeenLiveEndsTheCycle replays issue #8: nmcli reports
// success and the monitor has already seen the link, but its update hasn't
// reached the main loop. The daemon must not log "still disconnected" or arm
// another attempt.
func TestRecovery_SuccessSeenLiveEndsTheCycle(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	d, buf := newTestDaemonWithLog(time.Hour, func(context.Context) error {
		live.set(wifiUp)
		return nil
	})
	d.config.WifiRecoveryMax = time.Hour
	d.currentState = live.get
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	if ch := d.finishRecovery(ctx, run()); ch != nil {
		t.Error("a follow-up attempt was armed though wifi is up")
	}
	log := buf.String()
	if strings.Contains(log, "still disconnected") {
		t.Errorf("logged still disconnected after a success that is visible:\n%s", log)
	}
	if !strings.Contains(log, "reconnected after 1 recovery attempt(s)") {
		t.Errorf("expected the reconnection to be logged:\n%s", log)
	}
	if d.lastState.WifiStatus != network.WifiStatusConnected {
		t.Errorf("last state not updated: %+v", d.lastState)
	}
}

// TestRecovery_SuccessNotYetVisibleKeepsASafetyNet: if the monitor hasn't
// seen the link yet, a follow-up stays armed, but the log must not say the
// attempt left wifi disconnected.
func TestRecovery_SuccessNotYetVisibleKeepsASafetyNet(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	d, buf := newTestDaemonWithLog(time.Hour, func(context.Context) error { return nil })
	d.config.WifiRecoveryMax = time.Hour
	d.currentState = live.get
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	if ch := d.finishRecovery(ctx, run()); ch == nil {
		t.Fatal("expected a follow-up attempt to stay armed")
	}
	log := buf.String()
	if strings.Contains(log, "still disconnected") {
		t.Errorf("logged still disconnected straight after a success:\n%s", log)
	}
	if !strings.Contains(log, "waiting for the link to come up") {
		t.Errorf("expected the safety-net wording:\n%s", log)
	}
}

// TestRecovery_HoldSurvivesTheMonitorsLateConnected: after finishRecovery
// sees the link live and ends the cycle, the monitor's own "connected" update
// arrives. It must not wipe the hold, so a drop moments later still resumes
// with the backoff from the attempt that had failed.
func TestRecovery_HoldSurvivesTheMonitorsLateConnected(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	var calls int
	d, clk := newSettleDaemon(t, func(context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("no AP")
		}
		live.set(wifiUp)
		return nil
	})
	d.currentState = live.get
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	for i := 0; i < 2; i++ { // one failure, then a success seen live
		run, _ := d.beginRecovery(ctx)
		d.finishRecovery(ctx, run())
	}
	clk.advance(2 * time.Second)
	update(ctx, d, wifiUp) // the monitor's update, late
	clk.advance(5 * time.Second)
	live.set(offline)
	update(ctx, d, offline)

	if d.recoveryAttempts != 1 {
		t.Errorf("attempts = %d, want 1 (the failure; the success doesn't count)", d.recoveryAttempts)
	}
	if got, want := d.recoveryDue.Sub(clk.t), 2*time.Minute; got != want {
		t.Errorf("next attempt in %v, want %v (backoff after one failure)", got, want)
	}
}

// nextIn is how long until the armed attempt.
func nextIn(d *Daemon, clk *fakeClock) time.Duration { return d.recoveryDue.Sub(clk.t) }

// TestRecovery_DropJustAfterASuccessWaitsTheFirstDelay is the reviewer's probe
// on #10: an attempt succeeds and the link is seen live, then wifi drops 5 s
// later. That must wait the first delay, as a fresh cycle did before the
// settle window, not the doubled one.
func TestRecovery_DropJustAfterASuccessWaitsTheFirstDelay(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	d, clk := newSettleDaemon(t, func(context.Context) error {
		live.set(wifiUp)
		return nil
	})
	d.currentState = live.get
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run())
	clk.advance(5 * time.Second)
	live.set(offline)
	update(ctx, d, offline)

	if got := nextIn(d, clk); got != time.Minute {
		t.Errorf("next attempt in %v, want %v", got, time.Minute)
	}
	if d.recoveryAttempts != 0 {
		t.Errorf("attempts = %d, want 0", d.recoveryAttempts)
	}
}

// TestRecovery_DropAfterAnUnseenSuccessWaitsTheFirstDelay: the success wasn't
// visible yet, so the safety net was armed at the doubled delay; the monitor
// then reports connected, and wifi drops 5 s later. The resumed cycle must not
// inherit the safety net's longer wait.
func TestRecovery_DropAfterAnUnseenSuccessWaitsTheFirstDelay(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	d, clk := newSettleDaemon(t, func(context.Context) error { return nil })
	d.currentState = live.get
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run()) // safety net armed at 2m
	clk.advance(3 * time.Second)
	live.set(wifiUp)
	update(ctx, d, wifiUp)
	clk.advance(5 * time.Second)
	live.set(offline)
	update(ctx, d, offline)

	if got := nextIn(d, clk); got != time.Minute {
		t.Errorf("next attempt in %v, want %v", got, time.Minute)
	}
}

// TestRecovery_DropDuringAnAttemptDoesNotCountIt: wifi reconnects while an
// attempt is still running, then drops. The running attempt hasn't failed, so
// the resumed cycle waits the first delay.
func TestRecovery_DropDuringAnAttemptDoesNotCountIt(t *testing.T) {
	ctx := context.Background()
	d, clk := newSettleDaemon(t, func(context.Context) error { return nil })
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, offline)
	run, _ := d.beginRecovery(ctx) // in flight
	update(ctx, d, wifiUp)
	clk.advance(2 * time.Second)
	update(ctx, d, offline)
	d.finishRecovery(ctx, run()) // result of the earlier cycle

	if got := nextIn(d, clk); got != time.Minute {
		t.Errorf("next attempt in %v, want %v", got, time.Minute)
	}
}

// TestOnStateUpdate_StaleQueuedUpdateLosesToLiveState: finishRecovery has
// already applied a live "connected"; a "disconnected" still queued from
// before must not move the env file back or count as a new drop.
func TestOnStateUpdate_StaleQueuedUpdateLosesToLiveState(t *testing.T) {
	ctx := context.Background()
	live := &liveState{st: offline}
	d, buf := newTestDaemonWithLog(time.Minute, func(context.Context) error {
		live.set(wifiUp)
		return nil
	})
	d.config.WifiRecoveryMax = 10 * time.Minute
	d.currentState = live.get
	defer d.stopRecoveryTimer()
	d.lastWifiStatus = network.WifiStatusConnected

	d.onStateUpdate(ctx, offline)
	run, _ := d.beginRecovery(ctx)
	d.finishRecovery(ctx, run()) // applies the live wifiUp

	if ch := d.onStateUpdate(ctx, offline); ch != nil { // the stale queued one
		t.Error("a stale queued update armed recovery")
	}
	if d.lastState.WifiStatus != network.WifiStatusConnected {
		t.Errorf("last state went back to %q", d.lastState.WifiStatus)
	}
	if strings.Contains(buf.String(), "resuming recovery") {
		t.Errorf("a stale update was taken as a drop:\n%s", buf.String())
	}
}
