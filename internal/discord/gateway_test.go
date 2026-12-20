package discord

import (
	"testing"
	"time"
)

func TestHeartbeatIntervalFromMillis(t *testing.T) {
	cases := []struct {
		name string
		ms   int
		want time.Duration
	}{
		{name: "zero", ms: 0, want: defaultHeartbeatIntervalMillis * time.Millisecond},
		{name: "negative", ms: -1, want: defaultHeartbeatIntervalMillis * time.Millisecond},
		{name: "below minimum", ms: minHeartbeatIntervalMillis - 1, want: defaultHeartbeatIntervalMillis * time.Millisecond},
		{name: "minimum", ms: minHeartbeatIntervalMillis, want: minHeartbeatIntervalMillis * time.Millisecond},
		{name: "normal", ms: 41250, want: 41250 * time.Millisecond},
		{name: "maximum", ms: maxHeartbeatIntervalMillis, want: maxHeartbeatIntervalMillis * time.Millisecond},
		{name: "above maximum", ms: maxHeartbeatIntervalMillis + 1, want: defaultHeartbeatIntervalMillis * time.Millisecond},
		{name: "huge", ms: int(^uint(0) >> 1), want: defaultHeartbeatIntervalMillis * time.Millisecond},
		{name: "minimum int", ms: -int(^uint(0)>>1) - 1, want: defaultHeartbeatIntervalMillis * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := heartbeatIntervalFromMillis(tc.ms)
			if got != tc.want {
				t.Fatalf("heartbeatIntervalFromMillis(%d) = %v, want %v", tc.ms, got, tc.want)
			}
			if got <= 0 {
				t.Fatalf("heartbeatIntervalFromMillis(%d) = %v, must be positive", tc.ms, got)
			}
		})
	}
}
