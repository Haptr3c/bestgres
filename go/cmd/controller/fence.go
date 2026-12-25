package controller

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"
)

// Patroni holds a lease while its Postgres is the primary, and stops Postgres when it cannot renew
// it. But a Patroni that hangs stops nothing: after 30 seconds a replica takes over, and the old
// primary keeps confirming writes that are lost later. Patroni leaves this case to a hardware or
// kernel watchdog, which containers do not have, so the controller takes that part.
//
// Patroni renews the lease every 10 seconds, or up to 14 without the Kubernetes API, when it asks the
// replicas instead. So in the worst case it has 16 seconds left when Patroni stops. The last check can
// start just before the limit, and takes up to fenceTimeout.
const (
	fenceInterval = time.Second
	fenceTimeout  = 3 * time.Second
	fenceLimit    = 12 * time.Second
)

// fence decides when a primary has to stop because its Patroni does not answer
type fence struct {
	primary    bool // according to the last answer
	lastAnswer time.Time
}

// patroniState is what the fence needs to know from Patroni
type patroniState struct {
	alive   bool // Patroni answers, and its main loop is not stuck
	known   bool // the fields below are filled in
	primary bool
	paused  bool // in maintenance mode there is no failover, so Postgres may run without Patroni
}

// mustStop takes the latest state and tells whether Postgres has to be stopped now
func (f *fence) mustStop(now time.Time, state patroniState) bool {
	if state.alive {
		f.lastAnswer = now
		if state.known {
			f.primary = state.primary && !state.paused
		}
		return false
	}
	return f.primary && now.Sub(f.lastAnswer) >= fenceLimit
}

// runFence ends the container when Patroni hangs on a primary. The kernel then kills every process in
// it, also those that no longer react to signals, and the restarted container joins as a replica.
func runFence() {
	f := &fence{lastAnswer: time.Now()}
	for {
		if f.mustStop(time.Now(), askPatroni()) {
			log.Printf("Patroni has not answered for %v and may lose its lease, stopping the primary", fenceLimit)
			os.Exit(1)
		}
		time.Sleep(fenceInterval)
	}
}

func askPatroni() patroniState {
	httpClient := http.Client{Timeout: fenceTimeout}
	// This one does not need the database, so a busy Postgres does not make Patroni look dead
	resp, err := httpClient.Get("http://localhost:8008/liveness")
	if err != nil {
		return patroniState{}
	}
	resp.Body.Close()
	state := patroniState{alive: resp.StatusCode == http.StatusOK}

	resp, err = httpClient.Get("http://localhost:8008/patroni")
	if err != nil {
		return state
	}
	defer resp.Body.Close()
	var answer struct {
		Role  string `json:"role"`
		Pause bool   `json:"pause"`
	}
	if json.NewDecoder(resp.Body).Decode(&answer) == nil && answer.Role != "" {
		state.known = true
		state.primary = answer.Role == "primary" || answer.Role == "master"
		state.paused = answer.Pause
	}
	return state
}
