package controller

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
)

func TestFailureReason(t *testing.T) {
	const lost = "recovery ended before configured recovery target was reached"
	for output, want := range map[string]string{
		"LOG:  redo done\n2026-12-26 08:03:00.107 UTC [62] FATAL:  " + lost + "\nLOG:  shutting down\nTraceback\n":                                       lost,
		"2026-12-26 08:00:00.000 P00  ERROR: [056]: unable to find a valid repository\nINFO: x\n":                                                        "[056]: unable to find a valid repository",
		"FATAL:  " + lost + "\nFATAL:  the database system is starting up\n":                                                                             lost,
		"2026-12-26 08:03:00,923 ERROR: Error creating replica\n":                                                                                        "",
		`{"timestamp":"x","pid":62,"error_severity":"FATAL","state_code":"XX000","message":"database \"a\" is damaged","backend_type":"startup"}` + "\n": `database "a" is damaged`,
		`{"timestamp":"x","pid":62,"error_severity":"ERROR","message":"x"}` + "\n":                                                                       "",
		"FATAL:  " + strings.Repeat("x", 5000) + "\n":                                                                                                    strings.Repeat("x", 1016),
	} {
		reason := &failureReason{}
		watched := reason.watch(io.Discard)
		for _, part := range []string{output[:20], output[20:]} { // lines can arrive in pieces
			if n, err := fmt.Fprint(watched, part); err != nil || n != len(part) {
				t.Fatal(n, err)
			}
		}
		if got := reason.String(); got != want {
			t.Errorf("%.80q: got %.80q, want %.80q", output, got, want)
		}
	}
}

func TestReasonIsOnlyReportedInDrills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	cluster := &bestgresv1.BGCluster{}
	newFailureReason(cluster).report(path)
	if newFailureReason(cluster).watch(io.Discard) != io.Discard {
		t.Error("the output of an ordinary cluster is watched")
	}
	cluster.Labels = map[string]string{bestgresv1.RestoreDrillLabel: "x"}
	reason := newFailureReason(cluster)
	fmt.Fprintln(reason.watch(io.Discard), "FATAL:  why")
	reason.report(path)
	if got, err := os.ReadFile(path); err != nil || string(got) != "why" {
		t.Errorf("got %q %v", got, err)
	}
}

func TestOutputOfTheCommandIsWatched(t *testing.T) {
	reason := &failureReason{}
	exited, err := startCommand([]string{"sh", "-c", "sleep 60 & echo 'FATAL:  why' >&2; exit 3"}, "", reason)
	if err != nil {
		t.Fatal(err)
	}
	if code := <-exited; code != 3 || reason.String() != "why" {
		t.Errorf("got %d %q", code, reason)
	}
}
