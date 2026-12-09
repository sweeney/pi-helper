package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/envwriter"
	"github.com/sweeney/pi-helper/internal/network"
	"github.com/sweeney/pi-helper/internal/wifi"
)

// Tests for the recovery timing of issue #12: at once when NetworkManager has
// given up with no-secrets, a minimum delay after any other drop (resumed
// cycles included), and a short fixed retry after a no-secrets failure.

// errHandshake is a "connection up" that failed for want of secrets, as
// wifi.NMConnectionUp reports it.
var errHandshake = fmt.Errorf("nmcli connection up %q: exit status 4: Passwords or encryption keys are required: %w", homeConn, wifi.ErrNoSecrets)

// timingNM is a NetworkManager fake for the drop check.
type timingNM struct {
	gaveUp bool
	err    error
	checks atomic.Int32
	since  time.Time
}

func (n *timingNM) funcs() *NMFuncs {
	f := noNMFuncs()
	f.GaveUpNoSecrets = func(_ context.Context, since time.Time) (bool, error) {
		n.checks.Add(1)
		n.since = since
		return n.gaveUp, n.err
	}
	return f
}

// newTimingDaemon is a daemon with the default timing (60 s first delay, 15 s
// minimum, 15 s no-secrets retry) on a fake clock. recover counts attempts.
func newTimingDaemon(t *testing.T, nm *NMFuncs, recover func(context.Context) error) (*Daemon, *fakeClock, *atomic.Int32) {
	t.Helper()
	var ups atomic.Int32
	d, clk := newSettleDaemon(t, func(ctx context.Context) error {
		ups.Add(1)
		if recover == nil {
			return nil
		}
		return recover(ctx)
	})
	def := DefaultConfig()
	d.config.WifiRecoveryDelay = def.WifiRecoveryDelay
	d.config.WifiRecoveryMinDelay = def.WifiRecoveryMinDelay
	d.config.WifiRecoveryNoSecretsRetry = def.WifiRecoveryNoSecretsRetry
	if nm != nil {
		d.config.NMFuncs = nm
	}
	d.lastWifiStatus = network.WifiStatusConnected
	return d, clk, &ups
}

// fire runs what the armed timer would: the drop check or an attempt.
func fire(t *testing.T, ctx context.Context, d *Daemon) error {
	t.Helper()
	if d.wifiRecoveryTimer == nil {
		t.Fatal("nothing is armed")
	}
	return runAttempt(t, ctx, d)
}

// dueIn is how long from now the armed timer fires.
func dueIn(t *testing.T, d *Daemon, clk *fakeClock) time.Duration {
	t.Helper()
	if d.wifiRecoveryTimer == nil || d.recoveryDue.IsZero() {
		t.Fatal("nothing is armed")
	}
	return d.recoveryDue.Sub(clk.t)
}

func TestTiming_NoSecretsDropAttemptsAtOnce(t *testing.T) {
	ctx := context.Background()
	nm := &timingNM{gaveUp: true}
	d, clk, ups := newTimingDaemon(t, nm.funcs(), nil)

	update(ctx, d, offline)
	if got := dueIn(t, d, clk); got != 0 {
		t.Fatalf("with NM given up, the check should be armed at once, got %v", got)
	}
	if err := fire(t, ctx, d); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if nm.checks.Load() != 1 || ups.Load() != 1 {
		t.Fatalf("checks=%d attempts=%d, want 1 and 1", nm.checks.Load(), ups.Load())
	}
	if want := clk.t.Add(-noSecretsLookback); !nm.since.Equal(want) {
		t.Errorf("check read NM's log from %v, want %v", nm.since, want)
	}
	if d.recoveryAttempts != 1 {
		t.Errorf("attempts = %d, want 1", d.recoveryAttempts)
	}
}

func TestTiming_OrdinaryDropWaitsTheUsualDelay(t *testing.T) {
	for _, tt := range []struct {
		name   string
		nm     *timingNM
		log    string
		checks int32 // a clean "still trying" is re-checked at the minimum delay
	}{
		{"NM still trying", &timingNM{}, "", 2},
		{"NM log unreadable", &timingNM{err: errors.New("journalctl: exit status 1")}, "could not tell", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			d, clk, ups := newTimingDaemon(t, tt.nm.funcs(), nil)
			drop := clk.t

			update(ctx, d, offline)
			clk.advance(2 * time.Second) // the check takes a moment
			if err := fire(t, ctx, d); !errors.Is(err, errNMStillTrying) {
				t.Fatalf("check: got %v, want errNMStillTrying", err)
			}
			if ups.Load() != 0 {
				t.Fatal("attempted while NM was still handling the drop")
			}
			if d.recoveryAttempts != 0 {
				t.Errorf("the check counted as an attempt (%d)", d.recoveryAttempts)
			}
			if tt.checks > 1 {
				// Past the 2 s re-check already, so the next is at the minimum.
				if want := drop.Add(15 * time.Second); !d.recoveryDue.Equal(want) {
					t.Fatalf("re-check due %v after the drop, want 15s", d.recoveryDue.Sub(drop))
				}
				clk.t = d.recoveryDue
				if err := fire(t, ctx, d); !errors.Is(err, errNMStillTrying) {
					t.Fatalf("re-check: got %v, want errNMStillTrying", err)
				}
			}
			if want := drop.Add(time.Minute); !d.recoveryDue.Equal(want) {
				t.Errorf("attempt due %v after the drop, want 1m", d.recoveryDue.Sub(drop))
			}
			if !strings.Contains(logOf(d), tt.log) {
				t.Errorf("log should contain %q:\n%s", tt.log, logOf(d))
			}

			// The attempt itself then runs without another check.
			clk.t = d.recoveryDue
			fire(t, ctx, d)
			if ups.Load() != 1 || tt.nm.checks.Load() != tt.checks {
				t.Errorf("attempts=%d checks=%d, want 1 and %d", ups.Load(), tt.nm.checks.Load(), tt.checks)
			}
		})
	}
}

func TestTiming_MinimumDelayAppliesToAShortConfiguredDelay(t *testing.T) {
	// The minimum is capped at --wifi-recovery-delay: a shorter delay is
	// the user's choice and is kept.
	ctx := context.Background()
	d, clk, _ := newTimingDaemon(t, nil, nil)
	d.config.WifiRecoveryDelay = 5 * time.Second
	update(ctx, d, offline)
	if got := dueIn(t, d, clk); got != 5*time.Second {
		t.Errorf("first attempt in %v, want the configured 5s", got)
	}
}

// resumeAfterDue drops wifi, lets it reconnect briefly, and drops it again
// after the first attempt was due: the resumed cycle's attempt is overdue.
func resumeAfterDue(ctx context.Context, d *Daemon, clk *fakeClock) {
	update(ctx, d, offline) // due at +60s
	clk.advance(50 * time.Second)
	update(ctx, d, wifiUp)
	clk.advance(20 * time.Second) // +70s: within the settle window, past due
	update(ctx, d, offline)
}

func TestTiming_ResumedCycleWaitsTheMinimum(t *testing.T) {
	ctx := context.Background()
	d, clk, ups := newTimingDaemon(t, nil, nil)
	resumeAfterDue(ctx, d, clk)
	if !strings.Contains(logOf(d), "resuming recovery") {
		t.Fatalf("expected the cycle to resume:\n%s", logOf(d))
	}
	if got := dueIn(t, d, clk); got != 15*time.Second {
		t.Errorf("overdue resumed attempt in %v, want the 15s minimum", got)
	}
	if ups.Load() != 0 {
		t.Error("attempted at once")
	}
}

func TestTiming_ResumedCycleChecksNMFirst(t *testing.T) {
	t.Run("NM still trying: waits the minimum", func(t *testing.T) {
		ctx := context.Background()
		nm := &timingNM{}
		d, clk, ups := newTimingDaemon(t, nm.funcs(), nil)
		update(ctx, d, offline)
		fire(t, ctx, d) // the first drop's check: NM still trying
		resumeAfterDue(ctx, d, clk)
		drop := clk.t
		fire(t, ctx, d) // the resumed cycle's check
		if want := drop.Add(noSecretsRecheckAfter); !d.recoveryDue.Equal(want) {
			t.Fatalf("re-check due %v after the drop, want %v", d.recoveryDue.Sub(drop), noSecretsRecheckAfter)
		}
		clk.t = d.recoveryDue
		fire(t, ctx, d) // the re-check
		if ups.Load() != 0 {
			t.Fatal("attempted while NM was still handling the drop")
		}
		if want := drop.Add(15 * time.Second); !d.recoveryDue.Equal(want) {
			t.Errorf("attempt due %v after the drop, want 15s", d.recoveryDue.Sub(drop))
		}
	})
	t.Run("NM gave up: at once", func(t *testing.T) {
		ctx := context.Background()
		nm := &timingNM{}
		d, clk, ups := newTimingDaemon(t, nm.funcs(), nil)
		update(ctx, d, offline)
		fire(t, ctx, d)
		resumeAfterDue(ctx, d, clk)
		nm.gaveUp = true
		if got := dueIn(t, d, clk); got != 0 {
			t.Fatalf("check armed in %v, want at once", got)
		}
		fire(t, ctx, d)
		if ups.Load() != 1 {
			t.Errorf("attempts = %d, want 1", ups.Load())
		}
	})
}

// gaveUpLater is a drop check that finds NM still trying for the first
// `after` calls, then given up: pi-helper saw the drop before NM failed the
// activation.
func gaveUpLater(after int32) (*NMFuncs, *atomic.Int32) {
	var checks atomic.Int32
	f := noNMFuncs()
	f.GaveUpNoSecrets = func(context.Context, time.Time) (bool, error) {
		return checks.Add(1) > after, nil
	}
	return f, &checks
}

func TestTiming_DropSeenBeforeNMGaveUp(t *testing.T) {
	for _, tt := range []struct {
		name    string
		after   int32
		checkAt time.Duration // how long the first check takes
		wantAt  time.Duration // the attempt, after the drop
	}{
		{"gave up by the 2s re-check", 1, 0, noSecretsRecheckAfter},
		{"gave up by the re-check at the minimum", 2, 0, 15 * time.Second},
		{"slow first check: re-checked at the minimum", 1, 3 * time.Second, 15 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			nm, checks := gaveUpLater(tt.after)
			d, clk, ups := newTimingDaemon(t, nm, nil)
			drop := clk.t
			update(ctx, d, offline)
			clk.advance(tt.checkAt)
			for ups.Load() == 0 {
				if checks.Load() > 3 {
					t.Fatalf("no attempt after %d checks", checks.Load())
				}
				if d.recoveryDue.After(clk.t) {
					clk.t = d.recoveryDue
				}
				fire(t, ctx, d)
			}
			if got := clk.t.Sub(drop); got != tt.wantAt {
				t.Errorf("attempt %v after the drop, want %v", got, tt.wantAt)
			}
			if !strings.Contains(logOf(d), "given up (no-secrets)") {
				t.Errorf("log should say why it didn't wait:\n%s", logOf(d))
			}
		})
	}
}

func TestTiming_JournalCheckOff(t *testing.T) {
	ctx := context.Background()
	nm := &timingNM{gaveUp: true}
	d, clk, _ := newTimingDaemon(t, nm.funcs(), nil)
	d.config.WifiRecoveryNoJournalCheck = true
	update(ctx, d, offline)
	if got := dueIn(t, d, clk); got != time.Minute {
		t.Errorf("first attempt in %v, want the usual 1m", got)
	}
	clk.t = d.recoveryDue
	fire(t, ctx, d)
	if nm.checks.Load() != 0 {
		t.Errorf("NM's journal read %d times with the check off", nm.checks.Load())
	}
}

func TestTiming_ReconnectDuringCheckHoldsTheAttemptsDueTime(t *testing.T) {
	// A reconnection while the check is pending must hold the attempt's due
	// time, not the check's "now", or the resumed cycle would treat its
	// attempt as overdue.
	ctx := context.Background()
	nm := &timingNM{}
	d, clk, _ := newTimingDaemon(t, nm.funcs(), nil)
	drop := clk.t
	update(ctx, d, offline)
	update(ctx, d, wifiUp)
	if d.held == nil || !d.held.due.Equal(drop.Add(time.Minute)) {
		t.Fatalf("held cycle = %+v, want due 1m after the drop", d.held)
	}
}

func TestTiming_NoSecretsFailureRetriesSoonWithoutDoubling(t *testing.T) {
	ctx := context.Background()
	fail := errHandshake
	d, clk, _ := newTimingDaemon(t, nil, func(context.Context) error { return fail })

	update(ctx, d, offline)
	clk.t = d.recoveryDue
	for i := 1; i <= 3; i++ {
		fire(t, ctx, d)
		if got := dueIn(t, d, clk); got != 15*time.Second {
			t.Fatalf("after no-secrets failure %d: next attempt in %v, want 15s", i, got)
		}
		clk.t = d.recoveryDue
	}
	if !strings.Contains(logOf(d), "wanted secrets") {
		t.Errorf("log should say why the retry is soon:\n%s", logOf(d))
	}

	// Other failures still double, from where the backoff was: the no-secrets
	// failures didn't count towards it.
	fail = errors.New("Error: No network with SSID 'example.net' found")
	for i, want := range []time.Duration{2 * time.Minute, 4 * time.Minute} {
		fire(t, ctx, d)
		if got := dueIn(t, d, clk); got != want {
			t.Errorf("after other failure %d: next attempt in %v, want %v", i+1, got, want)
		}
		clk.t = d.recoveryDue
	}
}

func TestTiming_OtherFailuresDouble(t *testing.T) {
	ctx := context.Background()
	d, clk, _ := newTimingDaemon(t, nil, func(context.Context) error { return errors.New("Error: Timeout expired") })
	update(ctx, d, offline)
	clk.t = d.recoveryDue
	for i, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute} {
		fire(t, ctx, d)
		if got := dueIn(t, d, clk); got != want {
			t.Errorf("after failure %d: next attempt in %v, want %v", i+1, got, want)
		}
		clk.t = d.recoveryDue
	}
}

func TestTiming_NoSecretsRetriesAreCapped(t *testing.T) {
	// A password that really is wrong fails the same way every time: past
	// the cap, those failures back off like any other.
	ctx := context.Background()
	d, clk, _ := newTimingDaemon(t, nil, func(context.Context) error { return errHandshake })
	update(ctx, d, offline)
	clk.t = d.recoveryDue
	for i := 0; i < maxNoSecretsRetries; i++ {
		fire(t, ctx, d)
		clk.t = d.recoveryDue
	}
	fire(t, ctx, d)
	if got := dueIn(t, d, clk); got != 2*time.Minute {
		t.Errorf("past the cap: next attempt in %v, want the backoff's 2m", got)
	}
}

func TestTiming_NoSecretsRetryOffBacksOffAsBefore(t *testing.T) {
	ctx := context.Background()
	d, clk, _ := newTimingDaemon(t, nil, func(context.Context) error { return errHandshake })
	d.config.WifiRecoveryNoSecretsRetry = 0
	update(ctx, d, offline)
	clk.t = d.recoveryDue
	fire(t, ctx, d)
	if got := dueIn(t, d, clk); got != 2*time.Minute {
		t.Errorf("next attempt in %v, want 2m", got)
	}
}

func TestTiming_NoSecretsFoundAmongTries(t *testing.T) {
	// An attempt makes several tries (aimed, then plain); a handshake
	// failure on any of them is seen through the combined error.
	ctx := context.Background()
	n := &aimNM{
		conns: []string{homeConn},
		ssids: map[string]string{homeConn: "example.net"},
		upErr: map[string]error{
			homeConn + " on " + apGood: errHandshake,
			homeConn:                   errors.New("Error: Timeout expired"),
		},
	}
	d, clk := newAimDaemon(t, n)
	def := DefaultConfig()
	d.config.WifiRecoveryDelay = def.WifiRecoveryDelay
	d.config.WifiRecoveryMinDelay = def.WifiRecoveryMinDelay
	d.config.WifiRecoveryNoSecretsRetry = def.WifiRecoveryNoSecretsRetry
	d.lastWifiStatus = network.WifiStatusConnected

	update(ctx, d, onAPState(apGood))
	clk.advance(time.Hour)
	update(ctx, d, offline)
	clk.t = d.recoveryDue
	err := runAttempt(t, ctx, d)
	if !errors.Is(err, wifi.ErrNoSecrets) {
		t.Fatalf("combined error lost ErrNoSecrets: %v", err)
	}
	if !strings.Contains(err.Error(), "all wifi connections failed: ") || !strings.Contains(err.Error(), "; ") {
		t.Errorf("message format changed: %v", err)
	}
	if got := dueIn(t, d, clk); got != 15*time.Second {
		t.Errorf("next attempt in %v, want 15s", got)
	}
}

func TestTiming_ConfigValidate(t *testing.T) {
	def := DefaultConfig()
	if def.WifiRecoveryMinDelay != 15*time.Second || def.WifiRecoveryNoSecretsRetry != 15*time.Second {
		t.Errorf("defaults: min delay %v, no-secrets retry %v; want 15s and 15s", def.WifiRecoveryMinDelay, def.WifiRecoveryNoSecretsRetry)
	}
	for name, mutate := range map[string]func(*Config){
		"negative min delay":        func(c *Config) { c.WifiRecoveryMinDelay = -time.Second },
		"negative no-secrets retry": func(c *Config) { c.WifiRecoveryNoSecretsRetry = -time.Second },
	} {
		c := DefaultConfig()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	zero := DefaultConfig()
	zero.WifiRecoveryMinDelay, zero.WifiRecoveryNoSecretsRetry = 0, 0
	if err := zero.Validate(); err != nil {
		t.Errorf("zero (off) rejected: %v", err)
	}
}

// logOf is what the daemon has logged, for a daemon logging to a buffer.
func logOf(d *Daemon) string {
	if b, ok := d.logger.Writer().(interface{ String() string }); ok {
		return b.String()
	}
	return ""
}

// TestRun_NoSecretsDropAttemptsAtOnce drives Run: with NM given up, the drop
// check runs on Run's attempt goroutine and the attempt follows at once,
// although the configured delay is an hour.
func TestRun_NoSecretsDropAttemptsAtOnce(t *testing.T) {
	fn := newFakeNet(true)
	started := make(chan struct{}, 10)
	nm := &timingNM{gaveUp: true}

	var logs syncBuffer
	mon := network.NewMonitor(
		network.WithNetlinkProvider(fn),
		network.WithPollInterval(time.Hour),
		network.WithHostnameFunc(func() (string, error) { return "pi", nil }),
	)
	d := &Daemon{
		config: Config{
			EnvFilePath:          filepath.Join(t.TempDir(), "test.env"),
			PollInterval:         time.Hour,
			WifiRecoveryDelay:    time.Hour,
			WifiRecoveryMax:      time.Hour,
			WifiRecoveryMinDelay: 15 * time.Second,
			RecoveryTimeout:      5 * time.Second,
			NMFuncs:              nm.funcs(),
			RecoveryFunc: func(context.Context) error {
				started <- struct{}{}
				return nil
			},
		},
		logger:  log.New(&logs, "", 0),
		monitor: mon,
	}
	d.writer = envwriter.New(d.config.EnvFilePath)
	d.currentState = mon.State

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(logs.String(), "daemon running") {
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not start; log:\n%s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	fn.setWifi(false)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("no attempt after a no-secrets drop; log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "given up (no-secrets)") {
		t.Errorf("log should say why it didn't wait:\n%s", logs.String())
	}
}
