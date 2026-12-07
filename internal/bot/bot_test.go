package bot

import (
	"testing"
	"time"
)

func TestCheckGateway(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name      string
		ready     bool
		downSince time.Time
		wantDown  time.Time
		wantExit  bool
	}{
		{"ready resets timer", true, now.Add(-gatewayDeadAfter), time.Time{}, false},
		{"outage starts timer", false, time.Time{}, now, false},
		{"young outage tolerated", false, now.Add(-time.Minute), now.Add(-time.Minute), false},
		{"stale outage exits", false, now.Add(-gatewayDeadAfter - time.Second), now.Add(-gatewayDeadAfter - time.Second), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDown, gotExit := checkGateway(tt.ready, tt.downSince, now)
			if !gotDown.Equal(tt.wantDown) || gotExit != tt.wantExit {
				t.Errorf("checkGateway(%v, %v) = (%v, %v), want (%v, %v)",
					tt.ready, tt.downSince, gotDown, gotExit, tt.wantDown, tt.wantExit)
			}
		})
	}
}
