package wifi

import (
	"context"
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
		{"very near deadline gets the minimum", 3 * time.Second, 5 * time.Second},
		{"past deadline gets the minimum", -time.Second, 5 * time.Second},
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
