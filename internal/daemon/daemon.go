// Package daemon provides the main daemon loop for pi-helper.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sweeney/pi-helper/internal/envwriter"
	"github.com/sweeney/pi-helper/internal/network"
	"github.com/sweeney/pi-helper/internal/wifi"
)

// Config holds daemon configuration.
type Config struct {
	EnvFilePath       string
	PollInterval      time.Duration
	Verbose           bool
	WifiRecoveryDelay time.Duration               // Grace period before wifi recovery nudge (0 disables)
	WifiRecoveryMax   time.Duration               // Cap on the backoff between repeated recovery attempts; Validate requires > 0 (internally, 0 means no backoff)
	RecoveryTimeout   time.Duration               // Deadline for one recovery attempt; Validate requires > 0 (internally, 0 means only nmcli's own wait)
	RecoveryFunc      func(context.Context) error // Called to recover wifi; nil derives the connection from NetworkManager
	NMFuncs           *NMFuncs                    // NM operations; nil uses real nmcli

	// WifiRecoveryMinDelay is the least time after a drop before an attempt,
	// for a resumed cycle too, unless NetworkManager has given up with
	// no-secrets (then the attempt is made as soon as a check finds it).
	// Capped at WifiRecoveryDelay. 0 means no minimum.
	WifiRecoveryMinDelay time.Duration
	// WifiRecoveryNoSecretsRetry is the wait after an attempt that failed
	// for want of secrets (a failed handshake), in place of the doubling
	// backoff. 0 backs off as for any other failure.
	WifiRecoveryNoSecretsRetry time.Duration
	// WifiRecoveryNoJournalCheck turns off the check, on a drop, of
	// NetworkManager's journal for a no-secrets failure: every drop then
	// waits the usual delay.
	WifiRecoveryNoJournalCheck bool
}

// NMFuncs allows injecting NetworkManager operations for testing.
type NMFuncs struct {
	WifiConnections    func(ctx context.Context) ([]string, error)
	AutoconnectRetries func(ctx context.Context, connName string) (int, error)
	SetRetries         func(ctx context.Context, connName string, retries int) error
	ConnectionSSID     func(ctx context.Context, connName string) (string, error)
	ConnectionUp       func(ctx context.Context, connName string) error
	// ConnectionUpAP activates a connection on one access point (BSSID),
	// for this activation only. Nil skips aiming at a known-good AP.
	ConnectionUpAP func(ctx context.Context, connName, bssid string) error
	// WifiDeviceState returns NM's numeric state for the wifi device (e.g.
	// 50 = configuring). Nil skips the "NM is mid-activation" check.
	WifiDeviceState func(ctx context.Context) (int, error)
	// GaveUpNoSecrets reports whether NM's last activation of the wifi
	// device since `since` failed with no-secrets, with none started after
	// it. Nil skips the check, so every drop waits the usual delay.
	GaveUpNoSecrets func(ctx context.Context, since time.Time) (bool, error)

	// Power save, applied at start-up. Nil WirelessInterfaces skips it.
	WirelessInterfaces func() ([]string, error)
	PowerSaveEnabled   func(iface string) (bool, error)
	DisablePowerSave   func(iface string) error
}

// startupNMTimeout bounds the nmcli calls made at start-up (listing wifi
// connections, then reading and setting autoconnect-retries on each), so a
// wedged NetworkManager can't hold up the main loop.
const startupNMTimeout = 30 * time.Second

// ErrNoWifiConnections means NetworkManager has no saved wifi connection to
// bring up, so retrying cannot help until the configuration changes.
var ErrNoWifiConnections = errors.New("no NetworkManager wifi connections configured")

// errNMActivating means NetworkManager was itself still activating the wifi
// device, so the attempt was deferred rather than made.
var errNMActivating = errors.New("NetworkManager is still activating the wifi device")

// maxActivatingDeferrals caps how many attempts in a row are deferred because
// NM is mid-activation, so an activation that never finishes cannot postpone
// recovery for ever.
const maxActivatingDeferrals = 2

// reconnectSettle is how long a reconnection must last to end a recovery
// cycle. While NetworkManager has given up on the connection, the carrier can
// come up for a moment during association attempts with the old address
// still on the interface, which reads as connected. Without this, each such
// flicker restarted the cycle and pushed the next attempt back by a full
// delay.
const reconnectSettle = 30 * time.Second

// noSecretsLookback is how far back, from when pi-helper sees a drop, the
// check for NetworkManager's no-secrets failure reads its log. The failure
// can come first: in the field, before the monitor saw drops at once, NM
// failed 6 s before the monitor saw the link go (a poll can take up to
// --poll-interval).
const noSecretsLookback = 2 * time.Minute

// noSecretsRecheckAfter is when, after the drop, a check that found NM still
// trying is made again. pi-helper can see the drop before NM has failed the
// activation: in the field NM went to need-auth 0.1 s after the disconnect
// and to failed (no-secrets) 0.32 s after it. A last re-check comes at the
// minimum delay.
const noSecretsRecheckAfter = 2 * time.Second

// noSecretsCheckTimeout bounds that check.
const noSecretsCheckTimeout = 10 * time.Second

// maxNoSecretsRetries caps the short, fixed retries after no-secrets failures
// in one cycle. Past it they back off like any other failure, so a password
// that really is wrong doesn't mean an attempt every few seconds for ever.
const maxNoSecretsRetries = 5

// errNMStillTrying means the check made on a drop found NetworkManager had
// not given up with no-secrets, so it is still handling the drop itself and
// the attempt waits its usual time.
var errNMStillTrying = errors.New("NetworkManager has not given up")

// dropCheck is the check, made as soon as a drop is seen, for whether
// NetworkManager has already given up with no-secrets.
type dropCheck struct {
	drop  time.Time // when the drop was seen
	since time.Time // read NM's log from here
	due   time.Time // when the attempt is due if NM has not given up
}

// stableBSSIDAfter is how long the Pi must stay on one access point before
// recovery treats it as known to work. A roam that never completes, or one to
// an AP that drops the Pi again within seconds, shouldn't replace it.
const stableBSSIDAfter = 2 * time.Minute

// addressPollInterval is how often an attempt checks on an activation that
// has associated and is waiting for an address.
var addressPollInterval = 2 * time.Second

// heldCycle is a recovery cycle set aside by a reconnection that may not last.
type heldCycle struct {
	attempts  int       // attempts the cycle had made
	noSecrets int       // of those, failures retried at the fixed no-secrets delay
	due       time.Time // when its next attempt was due; zero if none was armed
	until     time.Time // a drop before this resumes the cycle
}

// NetworkManager device states an activation passes through once associated:
// ip-config, ip-check and secondaries (every activation passes through it,
// even with no secondary connections), then activated.
const (
	nmStateIPConfig    = 70
	nmStateIPCheck     = 80
	nmStateSecondaries = 90
	nmStateActivated   = 100
)

// nmActivating reports whether an NM device state is part of an activation in
// progress: prepare (40), config (50), ip-config (70), ip-check (80) or
// secondaries (90). need-auth (60) is excluded on purpose: on these Pis it is
// how a handshake timeout leads into the no-secrets failure that recovery
// exists to break.
func nmActivating(state int) bool {
	switch state {
	case 40, 50, nmStateIPConfig, nmStateIPCheck, nmStateSecondaries:
		return true
	}
	return false
}

// Validate rejects settings that would make recovery misbehave, e.g. a
// negative delay, which would turn the backoff into back-to-back attempts.
func (c Config) Validate() error {
	if c.WifiRecoveryDelay < 0 {
		return fmt.Errorf("wifi recovery delay must be >= 0 (0 disables), got %v", c.WifiRecoveryDelay)
	}
	if c.WifiRecoveryMax <= 0 {
		return fmt.Errorf("wifi recovery max delay must be > 0, got %v", c.WifiRecoveryMax)
	}
	if c.WifiRecoveryMinDelay < 0 {
		return fmt.Errorf("wifi recovery min delay must be >= 0, got %v", c.WifiRecoveryMinDelay)
	}
	if c.WifiRecoveryNoSecretsRetry < 0 {
		return fmt.Errorf("wifi recovery no-secrets retry must be >= 0, got %v", c.WifiRecoveryNoSecretsRetry)
	}
	if c.RecoveryTimeout <= 0 {
		return fmt.Errorf("wifi recovery timeout must be > 0, got %v", c.RecoveryTimeout)
	}
	if c.PollInterval <= 0 {
		return fmt.Errorf("poll interval must be > 0, got %v", c.PollInterval)
	}
	return nil
}

// DefaultConfig returns the default daemon configuration.
func DefaultConfig() Config {
	return Config{
		EnvFilePath:       "/run/pi-helper.env",
		PollInterval:      30 * time.Second,
		Verbose:           false,
		WifiRecoveryDelay: 60 * time.Second,
		WifiRecoveryMax:   10 * time.Minute,
		RecoveryTimeout:   2 * time.Minute,

		WifiRecoveryMinDelay:       15 * time.Second,
		WifiRecoveryNoSecretsRetry: 15 * time.Second,
	}
}

// Daemon coordinates the pi-helper components.
type Daemon struct {
	config            Config
	logger            *log.Logger
	monitor           *network.Monitor
	writer            envwriter.Writer
	lastState         network.State
	lastWifiStatus    string
	lastWifiSSID      string
	wifiRecoveryTimer *time.Timer
	recoveryAttempts  int              // attempts made since wifi was last connected
	recoveryAfterDrop bool             // recovery was armed by wifi dropping, not by the host being offline
	recoveryInFlight  bool             // an attempt is running: between beginRecovery and finishRecovery
	recoveryParked    bool             // nothing to bring up (no saved wifi connections): wait for wifi to change
	activatingDefers  int              // attempts in a row deferred because NM was mid-activation
	recoveryGen       int              // numbers recovery cycles; resetRecoveryCycle starts a new one
	inFlightGen       int              // the cycle the running attempt belongs to
	recoveryDue       time.Time        // when the armed timer fires; zero when none is armed
	noSecretsRetries  int              // failures this cycle retried at the fixed no-secrets delay
	dropCheck         *dropCheck       // the armed timer is for a drop check, not an attempt
	dropCheckInFlight *dropCheck       // the running "attempt" is that check
	lastAttemptOK     bool             // the last attempt to finish reported success
	held              *heldCycle       // cycle set aside by a recent reconnection
	curBSSID          string           // the AP the Pi is on now ("" when not associated or unknown)
	curBSSIDSince     time.Time        // when it got there
	curBSSIDSSID      string           // the network curBSSID belongs to
	goodBSSID         string           // the last AP it stayed on for stableBSSIDAfter
	goodBSSIDSSID     string           // the network goodBSSID belongs to
	now               func() time.Time // time.Now; nil uses it (tests replace it)

	// currentState reads the monitor's latest state directly. The monitor
	// drops updates for a subscriber whose buffer is full, so a transition can
	// be missed; recovery checks this rather than trusting that it saw every
	// one. Nil in tests.
	currentState func() network.State
}

// New creates a new Daemon with the given configuration.
func New(config Config) *Daemon {
	logger := log.New(os.Stderr, "[pi-helper] ", log.LstdFlags)

	d := &Daemon{
		config:  config,
		logger:  logger,
		monitor: network.NewMonitor(network.WithPollInterval(config.PollInterval), network.WithVerbose(config.Verbose)),
		writer:  envwriter.New(config.EnvFilePath),
	}
	d.currentState = d.monitor.State
	return d
}

// Run starts the daemon and blocks until shutdown.
func (d *Daemon) Run(ctx context.Context) error {
	// Set up signal handling
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	d.logger.Printf("starting pi-helper daemon")
	d.logger.Printf("writing to: %s", d.config.EnvFilePath)

	// Subscribe to network state changes
	stateCh := d.monitor.Subscribe()

	// Start the network monitor
	if err := d.monitor.Start(ctx); err != nil {
		return err
	}

	// Write initial state
	d.lastState = d.monitor.State()
	d.lastWifiStatus = d.lastState.WifiStatus
	d.noteInitialState()
	d.writeState(d.lastState)

	d.applyWifiConfig()

	d.logger.Printf("daemon running, press Ctrl+C to stop")

	// Recovery timer channel (nil until armed). If the host comes up with no
	// network at all, wifi recovery starts now: there will be no
	// connected→disconnected transition to arm it later.
	recoveryCh := d.handleWifiRecovery(ctx, d.lastState)

	// An attempt runs in its own goroutine so a slow nmcli never stops the
	// loop from writing state or acting on shutdown. resultCh is non-nil
	// while one is in flight; the timer case is disabled meanwhile so two
	// attempts never overlap.
	var resultCh chan error

	// Main loop: wait for state changes or shutdown
	for {
		timerCh := recoveryCh
		if resultCh != nil {
			timerCh = nil
		}
		select {
		case <-ctx.Done():
			d.logger.Printf("received shutdown signal, stopping...")
			d.stopRecoveryTimer()
			d.monitor.Stop()
			d.logger.Printf("daemon stopped")
			return nil

		case state, ok := <-stateCh:
			if !ok {
				return nil
			}
			recoveryCh = d.onStateUpdate(ctx, state)

		case <-timerCh:
			recoveryCh = nil
			run, next := d.beginRecovery(ctx)
			if run == nil {
				recoveryCh = next
				continue
			}
			resultCh = make(chan error, 1)
			go func(out chan<- error) { out <- run() }(resultCh)

		case err := <-resultCh:
			resultCh = nil
			recoveryCh = d.finishRecovery(ctx, err)
		}
	}
}

// recoverWifi nudges NetworkManager into reconnecting. The connection to bring
// up is derived from NM's own list of saved wifi connections rather than hard
// coded: recovery only ever runs while wifi is down, so the *active* connection
// cannot be consulted, but saved connections are listed regardless of link
// state. Candidates are tried in turn so a Pi with several saved networks
// recovers onto whichever one is actually in range.
func (d *Daemon) recoverWifi(ctx context.Context) error {
	return d.recoverWifiPreferring(ctx, d.lastWifiSSID, d.preferredBSSID())
}

// upTry is one "connection up" within an attempt: a connection, aimed at one
// access point when bssid is set.
type upTry struct{ conn, bssid string }

func (t upTry) String() string {
	if t.bssid == "" {
		return strconv.Quote(t.conn)
	}
	return strconv.Quote(t.conn) + " on " + t.bssid
}

// recoverWifiPreferring is recoverWifi with the preferred SSID and access
// point passed in, so it can run off the main goroutine without reading
// daemon state.
//
// With a known-good access point (preferBSSID), the preferred connection is
// first brought up on that AP only, then as usual. wpa_supplicant picks the
// AP that looks strongest, and from where some Pis sit that is an AP they
// can't hold (field data: a Pi roamed off its working AP onto ones that
// failed the handshake or dropped it, and the attempt's plain "connection up"
// let it choose again). Aiming applies to this one activation; the saved
// connection is not changed, and the plain fallback still lets it go
// anywhere if that AP has gone.
func (d *Daemon) recoverWifiPreferring(ctx context.Context, preferSSID, preferBSSID string) error {
	nm := d.nmFuncs()

	conns, err := nm.WifiConnections(ctx)
	if err != nil {
		return fmt.Errorf("listing NM wifi connections: %w", err)
	}
	if len(conns) == 0 {
		return ErrNoWifiConnections
	}

	aim := preferBSSID != "" && nm.ConnectionUpAP != nil
	candidates, matched := d.orderCandidatesFor(ctx, conns, preferSSID, aim)
	tries := make([]upTry, 0, len(candidates)+1)
	if aim && matched {
		tries = append(tries, upTry{conn: candidates[0], bssid: preferBSSID})
	}
	for _, conn := range candidates {
		tries = append(tries, upTry{conn: conn})
	}

	var errs triesError
	for i, try := range tries {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("%s: not tried: %w", try, err))
			continue
		}
		up := nm.ConnectionUp
		if try.bssid != "" {
			bssid := try.bssid
			up = func(ctx context.Context, conn string) error { return nm.ConnectionUpAP(ctx, conn, bssid) }
			d.logger.Printf("wifi: trying %q on the last access point that worked, %s", try.conn, bssid)
		}
		err := connectionUpWithin(ctx, up, try.conn, len(tries)-i)
		if err != nil && d.waitForAddress(ctx, nm) {
			// Only the device state was watched: what finished may be
			// NM's autoconnect or an earlier activation, not this try,
			// so don't credit it with the connection or the AP.
			d.logger.Printf("wifi: came up while waiting for an address after trying %s", try)
			return nil
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", try, err))
			continue
		}
		d.logger.Printf("wifi: brought up connection %s", try)
		return nil
	}
	return errs
}

// triesError is an attempt's failure: each try's error, kept so errors.Is
// can find what they wrap (wifi.ErrNoSecrets for one).
type triesError []error

func (e triesError) Error() string {
	msgs := make([]string, len(e))
	for i, err := range e {
		msgs[i] = err.Error()
	}
	return "all wifi connections failed: " + strings.Join(msgs, "; ")
}

func (e triesError) Unwrap() []error { return e }

// waitForAddress is called when a "connection up" has returned an error. If
// NetworkManager is still getting an address for the connection (ip-config,
// ip-check or secondaries: associated, DHCP under way or done), the next
// candidate's "connection up" would throw that progress away, and on a lossy
// link DHCP alone can take most of a minute (field data: associated for 45 s
// with no address, until NetworkManager gave up). So it waits, within the
// attempt's deadline, for the activation to finish. It reports whether it
// did.
func (d *Daemon) waitForAddress(ctx context.Context, nm NMFuncs) bool {
	if nm.WifiDeviceState == nil {
		return false
	}
	logged := false
	for {
		st, err := nm.WifiDeviceState(ctx)
		switch {
		case err != nil:
			return false
		case st == nmStateActivated:
			return true
		case st != nmStateIPConfig && st != nmStateIPCheck && st != nmStateSecondaries:
			return false
		}
		if !logged {
			d.logger.Printf("wifi: associated, waiting for an address (NM state %d) rather than starting over", st)
			logged = true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(addressPollInterval):
		}
	}
}

// connectionUpWithin runs up for conn with an equal share of ctx's remaining
// time among the `left` candidates still to try, so a slow first candidate
// cannot use up the whole attempt. Without a deadline, ctx is used as is.
func connectionUpWithin(ctx context.Context, up func(context.Context, string) error, conn string, left int) error {
	dl, ok := ctx.Deadline()
	if !ok || left <= 1 {
		return up(ctx, conn)
	}
	share := time.Until(dl) / time.Duration(left)
	cctx, cancel := context.WithTimeout(ctx, share)
	defer cancel()
	return up(cctx, conn)
}

// orderCandidatesFor puts the connection for preferSSID (the last SSID we were
// actually associated with) first, so a multi-network Pi retries the network it
// just lost before falling back to the others. NM connection names are not
// reliably the SSID (netplan names them "netplan-wlan0-<ssid>"), so the match
// is made on each connection's configured SSID field. It reports whether the
// first connection is the match; a single connection is only checked when
// checkSingle is set (to aim it at an access point of that network).
func (d *Daemon) orderCandidatesFor(ctx context.Context, conns []string, preferSSID string, checkSingle bool) ([]string, bool) {
	if preferSSID == "" || (len(conns) < 2 && !checkSingle) {
		return conns, false
	}

	nm := d.nmFuncs()
	if nm.ConnectionSSID == nil {
		return conns, false
	}

	for i, conn := range conns {
		ssid, err := nm.ConnectionSSID(ctx, conn)
		if err != nil {
			d.logger.Printf("wifi: %s: could not read SSID: %v", conn, err)
			continue
		}
		if ssid != preferSSID {
			continue
		}
		ordered := make([]string, 0, len(conns))
		ordered = append(ordered, conn)
		ordered = append(ordered, conns[:i]...)
		ordered = append(ordered, conns[i+1:]...)
		return ordered, true
	}
	return conns, false
}

// applyState publishes a state: logs the transition, records it, and writes
// the env file. A state equal to the last one is a no-op.
func (d *Daemon) applyState(st network.State) {
	if st.Equal(d.lastState) {
		return
	}
	d.logStateTransition(st)
	d.lastState = st
	d.rememberWifiSSID(st)
	d.noteBSSID(st)
	d.writeState(st)
}

// onStateUpdate handles an update from the monitor's channel.
//
// beginRecovery and finishRecovery read the monitor's live state ahead of the
// channel, so an update still queued there can be older than what has already
// been applied. Applying it would move the env file backwards, and a stale
// "disconnected" after a live "connected" would look like a fresh drop. So
// when the live state is readable it wins: the update is only the signal that
// something changed.
//
// This relies on the monitor setting its state before it notifies
// subscribers (see Monitor.poll), so the live state is never older than a
// queued update.
func (d *Daemon) onStateUpdate(ctx context.Context, st network.State) <-chan time.Time {
	if d.currentState != nil {
		st = d.currentState()
	}
	d.applyState(st)
	return d.handleWifiRecovery(ctx, st)
}

// logStateTransition logs the state change with before/after details.
func (d *Daemon) logStateTransition(newState network.State) {
	old := d.lastState

	var parts []string
	if old.Status != newState.Status {
		parts = append(parts, fmt.Sprintf("status: %s → %s", old.Status, newState.Status))
	}
	if old.WifiStatus != newState.WifiStatus {
		parts = append(parts, fmt.Sprintf("wifi: %s → %s", old.WifiStatus, newState.WifiStatus))
	}
	if old.IP != newState.IP {
		parts = append(parts, fmt.Sprintf("ip: %s → %s", old.IP, newState.IP))
	}
	if old.WifiSSID != newState.WifiSSID {
		parts = append(parts, fmt.Sprintf("ssid: %s → %s", old.WifiSSID, newState.WifiSSID))
	}
	if old.WifiBSSID != newState.WifiBSSID {
		parts = append(parts, fmt.Sprintf("bssid: %s → %s", old.WifiBSSID, newState.WifiBSSID))
	}
	if old.Type != newState.Type {
		parts = append(parts, fmt.Sprintf("type: %s → %s", old.Type, newState.Type))
	}

	if len(parts) > 0 {
		d.logger.Printf("network: state changed: %s", joinParts(parts))
	}
}

func joinParts(parts []string) string {
	result := parts[0]
	for _, p := range parts[1:] {
		result += ", " + p
	}
	return result
}

// rememberWifiSSID records the SSID while we are associated. Once the link
// drops the SSID is no longer reported, so this is the only chance to learn
// which network recovery should prefer.
func (d *Daemon) rememberWifiSSID(state network.State) {
	if state.WifiSSID != "" {
		d.lastWifiSSID = state.WifiSSID
	}
}

// noteInitialState learns from the state the daemon starts with, which
// doesn't pass through applyState. Without it, a Pi already associated when
// pi-helper (re)starts would never learn its network or access point if it
// stayed there until the link dropped.
func (d *Daemon) noteInitialState() {
	d.rememberWifiSSID(d.lastState)
	d.noteBSSID(d.lastState)
}

// noteBSSID follows which access point the Pi is on. When it leaves one (a
// roam, or the link dropping) after staying at least stableBSSIDAfter, that
// AP becomes the one recovery aims at. It is held in memory only, and is
// replaced only by another such stay.
//
// pi-helper's netlink subscription (rtnetlink link, address and route
// events) doesn't see a roam; nl80211 reports one, but pi-helper doesn't
// listen to it. So stays are seen at the monitor's poll interval: a stay is
// timed from the first poll that sees it, and a stay shorter than one poll
// may not be seen at all.
func (d *Daemon) noteBSSID(st network.State) {
	bssid := st.WifiBSSID
	if st.WifiStatus != network.WifiStatusConnected {
		bssid = ""
	}
	if bssid == d.curBSSID {
		return
	}
	now := d.clock()
	d.closeBSSID(now)
	d.curBSSID, d.curBSSIDSince, d.curBSSIDSSID = bssid, now, st.WifiSSID
}

// closeBSSID ends the stay on the current access point at now.
func (d *Daemon) closeBSSID(now time.Time) {
	if d.curBSSID != "" && now.Sub(d.curBSSIDSince) >= stableBSSIDAfter {
		if d.goodBSSID != d.curBSSID {
			d.logger.Printf("wifi: left access point %s after %v; recovery will aim there first", d.curBSSID, now.Sub(d.curBSSIDSince).Round(time.Second))
		}
		d.goodBSSID, d.goodBSSIDSSID = d.curBSSID, d.curBSSIDSSID
	}
}

// preferredBSSID is the access point recovery aims at: the one the Pi is on
// now if it has been there long enough (recovery normally runs with none),
// else the last one it stayed on, if that belongs to the network recovery
// prefers.
func (d *Daemon) preferredBSSID() string {
	if d.curBSSID != "" && d.curBSSIDSSID == d.lastWifiSSID && d.clock().Sub(d.curBSSIDSince) >= stableBSSIDAfter {
		return d.curBSSID
	}
	if d.goodBSSIDSSID != d.lastWifiSSID {
		return ""
	}
	return d.goodBSSID
}

// handleWifiRecovery manages the wifi recovery timer based on state updates.
// Returns a channel that fires when recovery should be attempted, or nil.
//
// Recovery is armed when wifi drops (connected→disconnected), and also when
// wifi is down while the host has no network at all (e.g. it booted without
// wifi). A host whose wifi is merely idle because it is on ethernet is left
// alone. Once armed, finishRecovery keeps re-arming with backoff until
// wifi reports connected: NetworkManager can block its own autoconnect after
// an auth failure (a handshake timeout is reported as a wrong key), so a single
// failed nudge would otherwise leave the host offline until power-cycled.
func (d *Daemon) handleWifiRecovery(ctx context.Context, state network.State) <-chan time.Time {
	if d.config.WifiRecoveryDelay == 0 {
		d.lastWifiStatus = state.WifiStatus
		return nil
	}

	prevWifi := d.lastWifiStatus
	d.lastWifiStatus = state.WifiStatus

	switch {
	case state.WifiStatus == network.WifiStatusConnected:
		// Set the cycle aside rather than forget it: if wifi drops again
		// within the settle window, it resumes where it was. With no cycle
		// under way, keep any hold already set: a repeated "connected" (the
		// monitor's update arriving after finishRecovery saw the link live)
		// must not wipe it.
		held := d.held
		if d.wifiRecoveryTimer != nil || d.recoveryAttempts > 0 {
			held = &heldCycle{attempts: d.failedAttempts(), noSecrets: d.noSecretsRetries, due: d.cycleDue(), until: d.clock().Add(reconnectSettle)}
		}
		if d.wifiRecoveryTimer != nil {
			d.logger.Printf("wifi: reconnected, holding recovery for %v in case it drops again", reconnectSettle)
			d.stopRecoveryTimer()
		}
		if d.recoveryAttempts > 0 {
			d.logger.Printf("wifi: reconnected after %d recovery attempt(s)", d.recoveryAttempts)
		}
		d.resetRecoveryCycle()
		d.held = held
		return nil

	case state.WifiStatus != network.WifiStatusDisconnected:
		// No wifi hardware: nothing to recover until it comes back. A driver
		// crash or reload (brcmfmac) makes wlan0 vanish and return, so
		// remember whether wifi was in use: if it was, its return counts as
		// a drop.
		inUse := prevWifi == network.WifiStatusConnected || d.recoveryAfterDrop
		d.stopRecoveryTimer()
		d.resetRecoveryCycle()
		d.recoveryAfterDrop = inUse
		return nil

	case prevWifi == network.WifiStatusConnected ||
		(d.recoveryAfterDrop && prevWifi != network.WifiStatusDisconnected):
		// Wifi just dropped (or came back from no-hardware after being in
		// use): start a fresh recovery cycle, or resume the one a brief
		// reconnection set aside. If an attempt is still running, the timer
		// waits for it (Run disables the timer case meanwhile, and
		// finishRecovery keeps this timer).
		held := d.takeHeld()
		d.resetRecoveryCycle()
		d.recoveryAfterDrop = true
		if held != nil {
			return d.resumeRecovery(held)
		}
		delay := d.afterDrop(d.recoveryDelay())
		d.logger.Printf("wifi: disconnected, will attempt recovery in %v", delay)
		return d.armAfterDrop(delay)

	case !d.recoveryAfterDrop && state.Status == network.StatusConnected:
		// Recovery armed only because the host was offline; another link
		// (ethernet) is now up, so idle wifi is no longer our business.
		if d.wifiRecoveryTimer != nil {
			d.logger.Printf("wifi: host online via %s, cancelled wifi recovery", describeType(state.Type))
			d.stopRecoveryTimer()
		}
		d.resetRecoveryCycle()
		return nil

	case d.wifiRecoveryTimer == nil && !d.recoveryInFlight && !d.recoveryParked &&
		state.Status != network.StatusConnected:
		// Down with no network and no cycle under way, e.g. booted offline.
		// recoveryAfterDrop is left alone: a cycle that began with wifi
		// dropping stays one, whatever updates arrive while an attempt runs.
		return d.armRecovery("down with no network")
	}

	if d.wifiRecoveryTimer != nil {
		return d.wifiRecoveryTimer.C
	}
	return nil
}

// resetRecoveryCycle forgets the current recovery cycle; the next one starts
// from the base delay.
//
// It also starts a new generation, so the result of an attempt from an
// earlier cycle that is still in flight can't affect the new one.
func (d *Daemon) resetRecoveryCycle() {
	d.recoveryGen++
	d.recoveryAttempts = 0
	d.noSecretsRetries = 0
	d.recoveryAfterDrop = false
	d.recoveryParked = false
	d.activatingDefers = 0
	d.lastAttemptOK = false
	d.held = nil
}

// failedAttempts is how many of this cycle's attempts are known to have
// failed: an attempt still running, or one that reported success, doesn't
// count. A cycle resumed after a brief reconnection backs off from this, so a
// drop just after a successful attempt waits the first delay again, as a
// fresh cycle would, not a doubled one.
func (d *Daemon) failedAttempts() int {
	n := d.recoveryAttempts
	if (d.recoveryInFlight || d.lastAttemptOK) && n > 0 {
		n--
	}
	return n
}

func (d *Daemon) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// takeHeld returns the cycle a reconnection set aside, if wifi has dropped
// again within the settle window, and forgets it either way.
func (d *Daemon) takeHeld() *heldCycle {
	held := d.held
	d.held = nil
	if held == nil || !d.clock().Before(held.until) {
		return nil
	}
	return held
}

// resumeRecovery continues a cycle that a brief reconnection interrupted. It
// keeps the attempt count, and the next attempt comes at the sooner of: when
// it was due (at once if that has passed), and the usual delay after the
// attempts that actually failed. The second covers a cycle whose last attempt
// succeeded: its follow-up timer was armed at the doubled delay, but a fresh
// cycle would have waited only the first one.
//
// Either way it is no sooner than the minimum delay after the drop: an
// attempt at once raced wpa_supplicant's own reconnection (field data: NM
// replaced that activation, the handshake then failed, and the outage was
// partly pi-helper's doing). The exception is NetworkManager having given
// up with no-secrets, found by the check armAfterDrop arranges.
func (d *Daemon) resumeRecovery(held *heldCycle) <-chan time.Time {
	d.recoveryAttempts = held.attempts
	d.noSecretsRetries = held.noSecrets
	delay := d.recoveryDelayAfter(held.attempts - held.noSecrets)
	if !held.due.IsZero() {
		delay = min(delay, max(held.due.Sub(d.clock()), 0))
	}
	delay = d.afterDrop(delay)
	d.logger.Printf("wifi: disconnected again within %v of reconnecting, resuming recovery: next attempt in %v", reconnectSettle, delay.Round(time.Second))
	return d.armAfterDrop(delay)
}

// afterDrop applies the minimum delay after a drop to delay. The minimum is
// capped at WifiRecoveryDelay, so a shorter configured delay is kept.
func (d *Daemon) afterDrop(delay time.Duration) time.Duration {
	return max(delay, min(d.config.WifiRecoveryMinDelay, d.config.WifiRecoveryDelay))
}

// armAfterDrop arms the attempt after a drop for delay from now. If
// NetworkManager can be asked whether it has given up with no-secrets, the
// timer fires at once for that check instead, and the attempt is made then
// if it has, or at the time it was due if not. Once NetworkManager has given
// up, nothing happens until something activates the connection, so the wait
// would only make the outage longer (field data: drops of 59-83 s, of which
// 60 s was the wait).
//
// If the check finds NetworkManager still trying, it is made again (see
// nextRecheck): pi-helper may have seen the drop before NetworkManager
// failed the activation.
func (d *Daemon) armAfterDrop(delay time.Duration) <-chan time.Time {
	if d.nmFuncs().GaveUpNoSecrets == nil || d.config.WifiRecoveryNoJournalCheck {
		return d.armRecoveryIn(delay)
	}
	now := d.clock()
	ch := d.armRecoveryIn(0)
	d.dropCheck = &dropCheck{drop: now, since: now.Add(-noSecretsLookback), due: now.Add(delay)}
	return ch
}

// nextRecheck is when to check again after check found NetworkManager still
// trying: noSecretsRecheckAfter after the drop, then the minimum delay after
// it, whichever is next after now and before the attempt is due. Zero if
// none is: the attempt itself is next.
func (d *Daemon) nextRecheck(check *dropCheck) time.Time {
	now := d.clock()
	for _, after := range []time.Duration{noSecretsRecheckAfter, min(d.config.WifiRecoveryMinDelay, d.config.WifiRecoveryDelay)} {
		if at := check.drop.Add(after); at.After(now) && at.Before(check.due) {
			return at
		}
	}
	return time.Time{}
}

// cycleDue is when the cycle's next attempt is due: when the timer fires, or
// when the attempt behind a pending or running drop check is due. Zero if
// none is armed.
func (d *Daemon) cycleDue() time.Time {
	switch {
	case d.dropCheck != nil:
		return d.dropCheck.due
	case d.dropCheckInFlight != nil && d.recoveryInFlight && d.inFlightGen == d.recoveryGen:
		return d.dropCheckInFlight.due
	}
	return d.recoveryDue
}

// recoveryDelay is the wait before the next attempt: WifiRecoveryDelay for
// the first, doubling per failed attempt up to WifiRecoveryMax. Failures
// retried at the fixed no-secrets delay don't double it.
func (d *Daemon) recoveryDelay() time.Duration {
	return d.recoveryDelayAfter(d.recoveryAttempts - d.noSecretsRetries)
}

// recoveryDelayAfter is the wait before the next attempt once n have failed.
func (d *Daemon) recoveryDelayAfter(n int) time.Duration {
	delay := d.config.WifiRecoveryDelay
	limit := max(d.config.WifiRecoveryMax, delay)
	for i := 0; i < n && delay < limit; i++ {
		delay *= 2
	}
	if delay > limit {
		delay = limit
	}
	return delay
}

// armRecovery (re)starts the recovery timer and returns its channel.
func (d *Daemon) armRecovery(why string) <-chan time.Time {
	delay := d.recoveryDelay()
	if d.recoveryAttempts == 0 {
		d.logger.Printf("wifi: %s, will attempt recovery in %v", why, delay)
	} else {
		d.logger.Printf("wifi: still disconnected after %d attempt(s), next recovery attempt in %v", d.recoveryAttempts, delay)
	}
	return d.armRecoveryIn(delay)
}

// armRecoveryIn (re)starts the recovery timer for delay, without logging. The
// timer is for an attempt: any drop check pending is dropped.
func (d *Daemon) armRecoveryIn(delay time.Duration) <-chan time.Time {
	d.stopRecoveryTimer()
	d.wifiRecoveryTimer = time.NewTimer(delay)
	d.recoveryDue = d.clock().Add(delay)
	return d.wifiRecoveryTimer.C
}

// wantsRecovery reports whether, given what the daemon last saw, wifi still
// needs recovering.
func (d *Daemon) wantsRecovery() bool {
	if d.config.WifiRecoveryDelay == 0 || d.lastWifiStatus != network.WifiStatusDisconnected {
		return false
	}
	return d.recoveryAfterDrop || d.lastState.Status != network.StatusConnected
}

// beginRecovery is called on the main goroutine when the recovery timer
// fires. It returns the attempt to run (off the main goroutine), or nil and
// the next timer channel if no attempt should run.
func (d *Daemon) beginRecovery(ctx context.Context) (run func() error, next <-chan time.Time) {
	d.wifiRecoveryTimer = nil
	d.recoveryDue = time.Time{}
	// Taken now: a timer armed below (stopRecoveryTimer included) clears it.
	check := d.dropCheck
	d.dropCheck = nil

	// Never nudge a link that is already up: "connection up" on an active
	// connection re-activates it, dropping it briefly. Nor idle wifi once
	// another link is up, in a cycle that began only because the host was
	// offline. The monitor may have dropped the update that would have told
	// us, so ask it directly, publish what it says, and run it through the
	// same policy as any update.
	if d.currentState != nil {
		if now := d.currentState(); !now.Equal(d.lastState) || now.WifiStatus != network.WifiStatusDisconnected {
			d.applyState(now)
			gen := d.recoveryGen
			next := d.handleWifiRecovery(ctx, now)
			if !d.wantsRecovery() {
				if now.WifiStatus != network.WifiStatusDisconnected {
					d.logger.Printf("wifi: now %s, skipping recovery", now.WifiStatus)
				} else {
					d.logger.Printf("wifi: host online via %s, skipping recovery", describeType(now.Type))
				}
				return nil, next
			}
			if d.recoveryGen != gen && d.wifiRecoveryTimer != nil {
				// The update started a new cycle (a drop we missed, or wifi
				// back from no-hardware after being in use): let its timer
				// run from the base delay.
				return nil, next
			}
			// Same cycle, still wanted: this attempt is due now. Drop any
			// timer the update armed (e.g. "down with no network" after a
			// missed status change), or the attempt would wait a full
			// backoff period for nothing.
			d.stopRecoveryTimer()
		}
	}

	d.recoveryAttempts++
	d.recoveryInFlight = true
	d.lastAttemptOK = false
	d.inFlightGen = d.recoveryGen
	d.dropCheckInFlight = check
	var gaveUp func(context.Context, time.Time) (bool, error)
	if check != nil {
		gaveUp = d.nmFuncs().GaveUpNoSecrets
	}

	recoveryFn := d.config.RecoveryFunc
	if recoveryFn == nil {
		preferSSID, preferBSSID := d.lastWifiSSID, d.preferredBSSID()
		recoveryFn = func(ctx context.Context) error { return d.recoverWifiPreferring(ctx, preferSSID, preferBSSID) }
	}
	timeout := d.config.RecoveryTimeout
	// On a slow boot, or a slow DHCP, NM may still be activating wifi when
	// the timer fires; "connection up" would restart that activation. Defer,
	// a bounded number of times.
	var deviceState func(context.Context) (int, error)
	if d.activatingDefers < maxActivatingDeferrals {
		deviceState = d.nmFuncs().WifiDeviceState
	}

	how := ""
	if d.config.RecoveryFunc == nil {
		how = " via nmcli connection up"
	}
	attempt, logger := d.recoveryAttempts, d.logger
	return func() error {
		attemptCtx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			attemptCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		if gaveUp != nil {
			// The drop check: attempt now only if NM has given up.
			cctx, cancel := context.WithTimeout(attemptCtx, noSecretsCheckTimeout)
			ok, err := gaveUp(cctx, check.since)
			cancel()
			if err != nil {
				return fmt.Errorf("%w (could not tell: %v)", errNMStillTrying, err)
			}
			if !ok {
				return errNMStillTrying
			}
			logger.Printf("wifi: NetworkManager has given up (no-secrets), not waiting")
		} else if deviceState != nil {
			if st, err := deviceState(attemptCtx); err == nil && nmActivating(st) {
				return fmt.Errorf("%w (state %d)", errNMActivating, st)
			}
		}
		// Logged here, after the deferral check, so a deferred attempt
		// doesn't log an attempt that never happened.
		logger.Printf("wifi: attempting recovery%s (attempt %d)", how, attempt)
		return recoveryFn(attemptCtx)
	}, nil
}

// finishRecovery is called on the main goroutine with an attempt's result, and
// returns the channel for the next attempt, or nil. After an attempt of the
// current cycle:
//
//   - success, and the monitor's live state already shows wifi up: that state
//     is published and ends the cycle (subject to the settle window);
//   - success, but the monitor hasn't seen the link yet: a follow-up attempt
//     is armed as a safety net and logged as waiting for the link, because
//     "connection up" returning 0 does not guarantee the link stays up. The
//     connected update, when it comes, cancels it;
//   - failure: the next attempt is armed with backoff.
//
// Nothing is armed once wifi is no longer wanted or the daemon is stopping.
func (d *Daemon) finishRecovery(ctx context.Context, err error) <-chan time.Time {
	d.recoveryInFlight = false
	check := d.dropCheckInFlight
	d.dropCheckInFlight = nil
	succeeded := false
	var retryIn time.Duration // > 0: the next attempt's wait, in place of the backoff
	var dueAt time.Time       // non-zero: the next attempt is due then
	var recheckAt time.Time   // non-zero: check NM again then, before dueAt
	switch {
	case d.inFlightGen != d.recoveryGen:
		// The cycle this attempt belonged to has ended (wifi came back, or
		// dropped again) while it ran. Its outcome says nothing about the
		// current cycle: don't let it park, defer or count against it.
		d.logger.Printf("wifi: result of an attempt from an earlier recovery cycle: %v", errOrOK(err))
	case errors.Is(err, errNMActivating):
		// Not an attempt: don't let it grow the backoff. (A drop while it ran
		// may already have reset the count.)
		if d.recoveryAttempts > 0 {
			d.recoveryAttempts--
		}
		d.activatingDefers++
		d.logger.Printf("wifi: %v, deferring recovery", err)
	case errors.Is(err, errNMStillTrying):
		// Not an attempt either: the check found NM still handling the
		// drop, so the attempt keeps the time it was due.
		if d.recoveryAttempts > 0 {
			d.recoveryAttempts--
		}
		if err != errNMStillTrying {
			d.logger.Printf("wifi: %v", err)
		}
		if check != nil {
			dueAt = check.due
			if err == errNMStillTrying {
				// A clean "not given up" (not a log that couldn't be read):
				// NM may just not have failed the activation yet.
				recheckAt = d.nextRecheck(check)
			}
		}
	case errors.Is(err, ErrNoWifiConnections):
		d.logger.Printf("wifi: recovery failed: %v; not retrying until wifi changes", err)
		d.recoveryParked = true
		d.stopRecoveryTimer()
		return nil
	case err != nil && errors.Is(err, wifi.ErrNoSecrets) && d.config.WifiRecoveryNoSecretsRetry > 0 &&
		d.noSecretsRetries < maxNoSecretsRetries:
		// The network answered but the handshake failed, often on one AP
		// that is failing it for now. Retry soon rather than back off: in
		// the field the third try of the same thing worked at once, after
		// waits of 2 and 4 minutes.
		//
		// This holds if any try of the attempt (one per candidate AP or
		// connection) failed on secrets, not only if all did: that AP got
		// as far as the handshake, so the network is answering, and
		// maxNoSecretsRetries bounds the cost of being wrong.
		d.activatingDefers = 0
		d.noSecretsRetries++
		retryIn = min(d.config.WifiRecoveryNoSecretsRetry, d.recoveryDelay())
		d.logger.Printf("wifi: recovery failed: %v", err)
	case err != nil:
		d.activatingDefers = 0
		d.logger.Printf("wifi: recovery failed: %v", err)
	default:
		d.activatingDefers = 0
		d.logger.Printf("wifi: recovery succeeded")
		succeeded = true
		d.lastAttemptOK = true
	}

	if ctx.Err() != nil {
		d.stopRecoveryTimer()
		return nil
	}
	// A state change while the attempt ran may already have armed a timer
	// (e.g. wifi came up and dropped again); keep it rather than doubling up.
	if d.wifiRecoveryTimer != nil {
		return d.wifiRecoveryTimer.C
	}
	if succeeded && d.currentState != nil {
		// The monitor may already have seen the link come up even though
		// its update hasn't reached the main loop yet: act on it now, so the
		// env file catches up and no follow-up attempt is armed.
		if now := d.currentState(); now.WifiStatus == network.WifiStatusConnected {
			d.applyState(now)
			return d.handleWifiRecovery(ctx, now)
		}
	}
	if !d.wantsRecovery() {
		return nil
	}
	if succeeded {
		// nmcli says the connection is up but the monitor hasn't seen it
		// yet. Keep a safety net, but don't claim the attempt failed.
		delay := d.recoveryDelay()
		d.logger.Printf("wifi: waiting for the link to come up; next recovery attempt in %v if it doesn't", delay)
		return d.armRecoveryIn(delay)
	}
	if !recheckAt.IsZero() {
		ch := d.armRecoveryIn(recheckAt.Sub(d.clock()))
		d.dropCheck = check
		return ch
	}
	if !dueAt.IsZero() {
		return d.armRecoveryIn(max(dueAt.Sub(d.clock()), 0))
	}
	if retryIn > 0 {
		d.logger.Printf("wifi: NetworkManager wanted secrets (a failed handshake), next recovery attempt in %v", retryIn)
		return d.armRecoveryIn(retryIn)
	}
	return d.armRecovery("still disconnected")
}

// attemptWifiRecovery runs one attempt synchronously: beginRecovery, the
// attempt itself, then finishRecovery. Run does the same with the attempt in
// a goroutine.
func (d *Daemon) attemptWifiRecovery(ctx context.Context) <-chan time.Time {
	run, next := d.beginRecovery(ctx)
	if run == nil {
		return next
	}
	return d.finishRecovery(ctx, run())
}

func errOrOK(err error) string {
	if err == nil {
		return "succeeded"
	}
	return err.Error()
}

func describeType(t string) string {
	if t == "" {
		return "another link"
	}
	return t
}

// stopRecoveryTimer stops and clears the wifi recovery timer.
func (d *Daemon) stopRecoveryTimer() {
	if d.wifiRecoveryTimer != nil {
		d.wifiRecoveryTimer.Stop()
		d.wifiRecoveryTimer = nil
	}
	d.recoveryDue = time.Time{}
	d.dropCheck = nil
}

// applyWifiConfig disables power save and ensures infinite autoconnect retries
// on all wireless interfaces/connections.
func (d *Daemon) applyWifiConfig() {
	nm := d.nmFuncs()
	if nm.WirelessInterfaces != nil {
		d.disablePowerSave(nm)
	}
	d.ensureInfiniteAutoconnectRetries()
}

// disablePowerSave turns off power save on every wireless interface.
func (d *Daemon) disablePowerSave(nm NMFuncs) {
	ifaces, err := nm.WirelessInterfaces()
	if err != nil {
		d.logger.Printf("wifi: failed to list wireless interfaces: %v", err)
		return
	}
	for _, iface := range ifaces {
		on, err := nm.PowerSaveEnabled(iface)
		if err != nil {
			d.logger.Printf("wifi: %s: could not read power save state: %v", iface, err)
			continue
		}
		if !on {
			d.logger.Printf("wifi: %s: power save already off", iface)
			continue
		}
		d.logger.Printf("wifi: %s: disabling power save...", iface)
		if err := nm.DisablePowerSave(iface); err != nil {
			d.logger.Printf("wifi: %s: error: %v", iface, err)
		} else {
			d.logger.Printf("wifi: %s: power save disabled", iface)
		}
	}
}

// nmFuncs returns the NM functions to use, falling back to real nmcli.
func (d *Daemon) nmFuncs() NMFuncs {
	if d.config.NMFuncs != nil {
		return *d.config.NMFuncs
	}
	return NMFuncs{
		WifiConnections:    wifi.NMWifiConnections,
		AutoconnectRetries: wifi.NMAutoconnectRetries,
		SetRetries:         wifi.NMSetAutoconnectRetries,
		ConnectionSSID:     wifi.NMConnectionSSID,
		ConnectionUp:       wifi.NMConnectionUp,
		ConnectionUpAP:     wifi.NMConnectionUpAP,
		WifiDeviceState:    wifi.NMWifiDeviceState,
		GaveUpNoSecrets:    wifi.NMGaveUpNoSecrets,
		WirelessInterfaces: wifi.WirelessInterfaces,
		PowerSaveEnabled:   wifi.PowerSaveEnabled,
		DisablePowerSave:   wifi.DisablePowerSave,
	}
}

// ensureInfiniteAutoconnectRetries sets autoconnect-retries=0 (infinite) on all
// NM wifi connections that don't already have it. This prevents NM from giving up
// after a fixed number of auth failures.
func (d *Daemon) ensureInfiniteAutoconnectRetries() {
	nm := d.nmFuncs()

	ctx, cancel := context.WithTimeout(context.Background(), startupNMTimeout)
	defer cancel()
	conns, err := nm.WifiConnections(ctx)
	if err != nil {
		d.logger.Printf("wifi: failed to list NM connections: %v", err)
		return
	}
	if len(conns) == 0 {
		return
	}

	for _, conn := range conns {
		retries, err := nm.AutoconnectRetries(ctx, conn)
		if err != nil {
			d.logger.Printf("wifi: %s: could not read autoconnect-retries: %v", conn, err)
			continue
		}
		if retries == 0 {
			d.logger.Printf("wifi: %s: autoconnect-retries already infinite", conn)
			continue
		}
		d.logger.Printf("wifi: %s: setting autoconnect-retries to infinite (was %d)...", conn, retries)
		if err := nm.SetRetries(ctx, conn, 0); err != nil {
			d.logger.Printf("wifi: %s: error: %v", conn, err)
		} else {
			d.logger.Printf("wifi: %s: autoconnect-retries set to infinite", conn)
		}
	}
}

// writeState writes the current network state to the env file.
func (d *Daemon) writeState(state network.State) {
	if d.writer == nil {
		return
	}
	vars := state.ToEnvVars()

	if err := d.writer.Write(vars); err != nil {
		d.logger.Printf("error writing env file: %v", err)
		return
	}

	if d.config.Verbose {
		d.logger.Printf("wrote state: status=%s type=%s ip=%s", state.Status, state.Type, state.IP)
	}
}
