package daemon

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sweeney/pi-helper/internal/envwriter"
	"github.com/sweeney/pi-helper/internal/network"
)

// fakeNet is a NetlinkProvider whose wlan0 can be connected or not; each
// change sends a link event so the monitor re-queries at once.
type fakeNet struct {
	mu     sync.Mutex
	wifiUp bool
	linkCh chan network.LinkInfo
}

func newFakeNet(wifiUp bool) *fakeNet {
	return &fakeNet{wifiUp: wifiUp, linkCh: make(chan network.LinkInfo, 10)}
}

func (f *fakeNet) Links() ([]network.LinkInfo, error) {
	return []network.LinkInfo{
		{Name: "lo", Index: 1, Up: true, Running: true},
		{Name: "wlan0", Index: 2, Up: true, Running: true},
	}, nil
}

func (f *fakeNet) Addrs(i int) ([]network.AddrInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i != 2 || !f.wifiUp {
		return nil, nil
	}
	return []network.AddrInfo{{LinkIndex: 2, IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)}}, nil
}

func (f *fakeNet) Routes() ([]network.RouteInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.wifiUp {
		return nil, nil
	}
	return []network.RouteInfo{{LinkIndex: 2, Gateway: net.ParseIP("192.0.2.1")}}, nil
}

func (f *fakeNet) Subscribe() (<-chan network.LinkInfo, <-chan network.AddrInfo, <-chan network.RouteInfo, chan struct{}, error) {
	return f.linkCh, make(chan network.AddrInfo), make(chan network.RouteInfo), make(chan struct{}), nil
}

func (f *fakeNet) setWifi(up bool) {
	f.mu.Lock()
	f.wifiUp = up
	f.mu.Unlock()
	f.linkCh <- network.LinkInfo{Name: "wlan0", Index: 2, Up: true, Running: true}
}

// syncBuffer is a log sink safe to read while the daemon writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestRun_RecoveryLoop drives Run itself: the attempt goroutine, resultCh,
// and the timer being held off while an attempt is in flight.
func TestRun_RecoveryLoop(t *testing.T) {
	fn := newFakeNet(true)
	var calls atomic.Int32
	started := make(chan int32, 10)
	release := make(chan error)

	var logs syncBuffer
	mon := network.NewMonitor(
		network.WithNetlinkProvider(fn),
		network.WithPollInterval(time.Hour),
		network.WithHostnameFunc(func() (string, error) { return "pi", nil }),
	)
	d := &Daemon{
		config: Config{
			EnvFilePath:       filepath.Join(t.TempDir(), "test.env"),
			PollInterval:      time.Hour,
			WifiRecoveryDelay: 20 * time.Millisecond,
			WifiRecoveryMax:   20 * time.Millisecond,
			RecoveryTimeout:   5 * time.Second,
			NMFuncs:           noNMFuncs(),
			RecoveryFunc: func(ctx context.Context) error {
				started <- calls.Add(1)
				select {
				case err := <-release:
					return err
				case <-ctx.Done():
					return ctx.Err()
				}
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

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; log:\n%s", what, logs.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitStarted := func(want int32) {
		t.Helper()
		select {
		case n := <-started:
			if n != want {
				t.Fatalf("attempt %d started, want %d", n, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("attempt %d never started; log:\n%s", want, logs.String())
		}
	}

	waitFor("the daemon to start", func() bool { return strings.Contains(logs.String(), "starting pi-helper daemon") })

	// Wifi drops: the first attempt starts after the delay.
	fn.setWifi(false)
	waitStarted(1)

	// While it runs, many timer periods pass; no second attempt may start.
	time.Sleep(200 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d attempts started while the first was in flight, want 1", n)
	}

	// It fails: the next is armed and runs.
	release <- errors.New("still down")
	waitStarted(2)

	// Wifi comes back while attempt 2 is in flight, then it succeeds.
	fn.setWifi(true)
	waitFor("the reconnect to be seen", func() bool { return strings.Contains(logs.String(), "reconnected") })
	release <- nil

	// No further attempts once wifi is back.
	time.Sleep(200 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d attempts, want 2 (none after wifi came back); log:\n%s", n, logs.String())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}
