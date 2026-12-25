package controller

import (
	"testing"
	"time"
)

func TestFenceStopsOnlyAPrimaryWithoutPatroni(t *testing.T) {
	primary := patroniState{alive: true, known: true, primary: true}
	replica := patroniState{alive: true, known: true}
	paused := patroniState{alive: true, known: true, primary: true, paused: true}
	silent := patroniState{}
	unsure := patroniState{alive: true}

	tests := []struct {
		name   string
		states []patroniState // one every 5 seconds
		want   bool
	}{
		{"primary that answers", []patroniState{primary, primary, primary, primary, primary}, false},
		{"primary that is silent for a moment", []patroniState{primary, silent, silent, primary, silent, silent}, false},
		{"primary that stays silent", []patroniState{primary, silent, silent, silent}, true},
		{"the role is unknown for a moment", []patroniState{primary, unsure, silent, silent, silent}, true},
		{"replica that stays silent", []patroniState{replica, silent, silent, silent, silent}, false},
		{"former primary that stays silent", []patroniState{primary, replica, silent, silent, silent}, false},
		{"maintenance mode", []patroniState{primary, paused, silent, silent, silent}, false},
		{"Patroni that never answered", []patroniState{silent, silent, silent, silent}, false},
	}
	for _, test := range tests {
		now := time.Now()
		f := &fence{lastAnswer: now}
		got := false
		for _, state := range test.states {
			got = f.mustStop(now, state)
			now = now.Add(5 * time.Second)
		}
		if got != test.want {
			t.Errorf("%s: got %v", test.name, got)
		}
	}
}
