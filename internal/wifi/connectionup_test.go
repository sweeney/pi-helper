package wifi

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestConnectionUpWait(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		deadline time.Duration // from now; 0 = no deadline
		want     time.Duration
	}{
		{"no deadline uses the maximum", 0, 45 * time.Second},
		{"far deadline is capped at the maximum", 2 * time.Minute, 45 * time.Second},
		{"near deadline leaves a margin", 30 * time.Second, 28 * time.Second},
		{"short deadline gets the minimum when it fits", 6 * time.Second, 5 * time.Second},
		{"very near deadline never waits past it", 3 * time.Second, 3 * time.Second},
		{"under a second gets the 1s floor", 500 * time.Millisecond, time.Second},
		{"past deadline gets the 1s floor", -time.Second, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.deadline != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, now.Add(tt.deadline))
				defer cancel()
			}
			if got := connectionUpWait(ctx, now); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseDeviceState(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"50 (connecting (configuring))\n", 50, false},
		{"100 (connected)", 100, false},
		{"30 (disconnected)\n", 30, false},
		{"", 0, true},
		{"connected", 0, true},
	}
	for _, tt := range tests {
		got, err := parseDeviceState(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("parseDeviceState(%q) = %d, %v; want %d, err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestConnectionUpArgs(t *testing.T) {
	got := connectionUpArgs("netplan-wlan0-example.net", "", 45*time.Second)
	want := "--wait 45 connection up id netplan-wlan0-example.net"
	if strings.Join(got, " ") != want {
		t.Errorf("plain: %q, want %q", strings.Join(got, " "), want)
	}
	got = connectionUpArgs("netplan-wlan0-example.net", "02:00:00:00:00:01", 28*time.Second)
	want = "--wait 28 connection up id netplan-wlan0-example.net ap 02:00:00:00:00:01"
	if strings.Join(got, " ") != want {
		t.Errorf("aimed: %q, want %q", strings.Join(got, " "), want)
	}
}
