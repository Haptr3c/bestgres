package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// standbyFixture stands in for Patroni, Postgres and pgBackRest
type standbyFixture struct {
	*standbyRunner
	role       string // the Patroni health check that succeeds
	lsn        string
	segment    int
	offset     int    // in the segment
	busy       bool   // it still has WAL to replay
	behind     int    // replicas
	newest     string // newest WAL segment in the repository
	repository error
	promotions int
	clock      time.Time
}

func newStandby(t *testing.T, promote bool) *standbyFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "dr", Namespace: "ns"},
		Spec:       bestgresv1.BGClusterSpec{Standby: &bestgresv1.StandbySpec{Promote: promote}},
	}
	f := &standbyFixture{
		role: "/standby-leader", lsn: "0/5000000", segment: 5, newest: "000000010000000000000004",
		clock: time.Unix(1_800_000_000, 0),
	}
	f.standbyRunner = &standbyRunner{
		Client:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build(),
		cluster: types.NamespacedName{Name: "dr", Namespace: "ns"},
		pgbackrest: func(args ...string) (string, error) {
			switch path := args[len(args)-1]; {
			case path == "info":
				return fmt.Sprintf(`[{"name":"db","archive":[{"id":"18-1","min":"000000010000000000000001","max":%q}]}]`, f.newest), f.repository
			case strings.HasSuffix(path, "/18-1"):
				return "0000000100000000\n0000000200000000\n", f.repository
			case strings.HasSuffix(path, "/"+f.newest[:16]):
				return "000000010000000000000001-0123.zst\n" + f.newest + "-4567.zst\n", f.repository
			}
			return "", f.repository
		},
		query: func(context.Context, string, string) (string, error) {
			return fmt.Sprintf(`{"lsn":%q,"segment":%d,"offset":%d,"segment_size":16777216,"last_transaction":1799999990,"waiting":%v,"behind":%d}`,
				f.lsn, f.segment, f.offset, !f.busy, f.behind), nil
		},
		answersOK: func(path string) bool { return path == f.role },
		promote:   func(context.Context) error { f.promotions++; return nil },
		now:       func() time.Time { return f.clock },
	}
	return f
}

// after moves the clock, runs one step and returns the resulting status
func (f *standbyFixture) after(t *testing.T, wait time.Duration, wantDone bool) bestgresv1.StandbyStatus {
	t.Helper()
	f.clock = f.clock.Add(wait)
	done, err := f.step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if done != wantDone {
		t.Fatalf("done is %v", done)
	}
	cluster := &bestgresv1.BGCluster{}
	if err := f.Get(context.Background(), f.cluster, cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Status.Standby == nil {
		return bestgresv1.StandbyStatus{}
	}
	return *cluster.Status.Standby
}

func TestStandbyReportsProgress(t *testing.T) {
	f := newStandby(t, false)
	status := f.after(t, 0, false)
	if status.Phase != bestgresv1.StandbyFollowing || status.PendingSegments != 0 || status.Message != "" ||
		status.ReplayedLSN != "0/5000000" || status.LastTransactionTime.Unix() != 1799999990 {
		t.Errorf("unexpected status %+v", status)
	}

	f.newest = "000000020000000000000006"
	if status = f.after(t, time.Minute, false); status.PendingSegments != 2 || status.Message != "" {
		t.Errorf("two segments are waiting, but got %+v", status)
	}
	if status = f.after(t, standbyStuckAfter, false); !strings.Contains(status.Message, "cannot be applied") {
		t.Errorf("no progress for a long time, but got %+v", status)
	}
	f.lsn, f.segment = "0/6000000", 6
	if status = f.after(t, time.Minute, false); status.PendingSegments != 1 || status.Message != "" {
		t.Errorf("it moves again, but got %+v", status)
	}

	f.repository = errors.New("no route to host")
	if status = f.after(t, time.Minute, false); !strings.Contains(status.Message, "no route to host") {
		t.Errorf("the repository is unreachable, but got %+v", status)
	}
	if f.promotions != 0 {
		t.Error("it was promoted without being asked")
	}
}

func TestStandbyPromotion(t *testing.T) {
	f := newStandby(t, true)
	if status := f.after(t, 0, false); !strings.Contains(status.Message, "to be sure") || f.promotions != 0 {
		t.Errorf("after %d promotions got %+v", f.promotions, status)
	}
	if status := f.after(t, standbyRetriedAfter, false); status.Phase != bestgresv1.StandbyPromoting || f.promotions != 1 {
		t.Errorf("after %d promotions got %+v", f.promotions, status)
	}
	f.role = "/primary"
	status := f.after(t, time.Minute, true)
	if status.Phase != bestgresv1.StandbyPromoted || status.PromotionTime.Unix() != f.clock.Unix() || status.ReplayedLSN == "" {
		t.Errorf("unexpected status %+v", status)
	}
	promoted := status.PromotionTime
	if status = f.after(t, time.Minute, true); !status.PromotionTime.Equal(promoted) {
		t.Error("a restart changed the promotion time")
	}
}

func TestPromotionWaitsForAllChanges(t *testing.T) {
	f := newStandby(t, true)
	waits := func(message string) {
		t.Helper()
		status := f.after(t, time.Second, false)
		if status.Phase != bestgresv1.StandbyPromoting || !strings.Contains(status.Message, message) || f.promotions != 0 {
			t.Errorf("after %d promotions got %+v, expected %q", f.promotions, status, message)
		}
	}
	f.repository = errors.New("no route to host")
	waits("no route to host")
	f.repository = nil
	f.newest = "000000020000000000000005"
	waits("until all changes")
	f.newest, f.busy = "000000010000000000000004", true
	waits("until all changes")
	f.busy, f.behind = false, 1
	waits("to be sure")
	f.clock = f.clock.Add(standbyRetriedAfter)
	waits("1 replicas")
	f.behind = 0
	// It is somewhere in the newest segment, and gets the rest of that only after an outage
	f.newest, f.lsn, f.offset = "000000010000000000000005", "0/5000100", 0x100
	waits("to be sure")
	f.repository = errors.New("no route to host")
	f.clock = f.clock.Add(standbyRetriedAfter)
	waits("no route to host")
	f.repository = nil
	waits("to be sure")
	f.lsn, f.offset = "0/5000200", 0x200
	f.clock = f.clock.Add(standbyRetriedAfter)
	waits("to be sure")
	if status := f.after(t, standbyRetriedAfter, false); f.promotions != 1 || status.Message != "" {
		t.Errorf("after %d promotions got %+v", f.promotions, status)
	}
	f.busy = true
	if f.after(t, time.Second, false); f.promotions != 1 {
		t.Errorf("there were %d promotions", f.promotions)
	}
}

func TestForcedPromotion(t *testing.T) {
	f := newStandby(t, true)
	cluster := &bestgresv1.BGCluster{}
	if err := f.Get(context.Background(), f.cluster, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.Standby.Force = true
	if err := f.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	f.repository = errors.New("no route to host")
	if f.after(t, 0, false); f.promotions != 1 {
		t.Errorf("there were %d promotions", f.promotions)
	}
	f.role = "/primary"
	if status := f.after(t, time.Minute, true); status.Phase != bestgresv1.StandbyPromoted || status.Message != forcedMessage {
		t.Errorf("it does not say that changes are missing: %+v", status)
	}
}

func TestOnlyTheStandbyLeaderActs(t *testing.T) {
	f := newStandby(t, true)
	f.role = "/replica"
	if status := f.after(t, 0, false); status.Phase != "" || f.promotions != 0 {
		t.Errorf("a replica acted: %+v", status)
	}
}

// target sets how far the operator allows a member to replay
func (f *standbyFixture) target(t *testing.T, name string) {
	t.Helper()
	cluster := &bestgresv1.BGCluster{}
	if err := f.Get(context.Background(), f.cluster, cluster); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(topology.StandbyTarget{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	cluster.Annotations = map[string]string{topology.StandbyTargetAnnotation: string(encoded)}
	if err := f.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
}

func TestShardedStandbyReportsItsRestorePoint(t *testing.T) {
	f := newStandby(t, false)
	f.sharded, f.gateDir = true, t.TempDir()
	write := func(name string, value any) {
		t.Helper()
		if err := writeJSON(filepath.Join(f.gateDir, name), value); err != nil {
			t.Fatal(err)
		}
	}
	if status := f.after(t, 0, false); status.RestorePoint != "" || status.Message != "" {
		t.Errorf("there is no target yet, but got %+v", status)
	}
	f.target(t, "b")
	// The new target did not reach this pod's volume. Being past the old one does not count.
	write(gateTargetFile, topology.StandbyTarget{Name: "a"})
	write(gateStopFile, gateStop{Name: "a", Start: 0x4000000, End: 0x4000080})
	if status := f.after(t, time.Minute, false); status.RestorePoint != "" {
		t.Errorf("it reached the previous restore point, but got %+v", status)
	}
	write(gateStopFile, gateStop{Name: "b", Start: 0x5000000, End: 0x5000080})
	if status := f.after(t, standbyStuckAfter, false); status.RestorePoint != "" || !strings.Contains(status.Message, "restore point b") {
		t.Errorf("it is stuck right before the restore point, but got %+v", status)
	}
	f.lsn = "0/5000080"
	if status := f.after(t, time.Minute, false); status.RestorePoint != "b" || status.Message != "" {
		t.Errorf("it reached the restore point, but got %+v", status)
	}
	// A new target is reported as soon as it is reached
	f.target(t, "c")
	write(gateStopFile, gateStop{Name: "c", Start: 0x5000080, End: 0x50000c0})
	f.lsn = "0/50000C0"
	if status := f.after(t, time.Second, false); status.RestorePoint != "c" {
		t.Errorf("it reached the next restore point, but got %+v", status)
	}
	f.lsn = "0/5000100"
	if status := f.after(t, time.Minute, false); status.RestorePoint != "" {
		t.Errorf("it is past the restore point, but got %+v", status)
	}
}

func TestPromotedShardsForgetTheSourceBeforeTheyConnect(t *testing.T) {
	f := newStandby(t, true)
	f.sharded, f.gateDir = true, t.TempDir()
	steps := []string{}
	f.leave = func(context.Context, *bestgresv1.BGCluster) error { steps = append(steps, "leave"); return nil }
	progress := f.query
	f.query = func(ctx context.Context, database, sql string) (string, error) {
		switch {
		case strings.Contains(sql, "current_setting('citus.node_conninfo')"):
			return "sslmode=verify-ca " + pgbackrest.CitusFenceMarker, nil
		case strings.Contains(sql, "RESET citus.node_conninfo"):
			steps = append(steps, "lift")
			return "", nil
		}
		return progress(ctx, database, sql)
	}

	// The leader that takes over may be behind the one that reported the restore point
	f.target(t, "a")
	if err := writeJSON(filepath.Join(f.gateDir, gateStopFile), gateStop{Name: "a", Start: 0x5000000, End: 0x5000080}); err != nil {
		t.Fatal(err)
	}
	f.after(t, 0, false)
	f.lsn, f.behind = "0/5000080", 1
	if status := f.after(t, 0, false); f.promotions != 0 || !strings.Contains(status.Message, "1 replicas") {
		t.Errorf("after %d promotions got %+v", f.promotions, status)
	}
	f.behind = 0
	if f.after(t, 0, false); f.promotions != 1 {
		t.Errorf("there were %d promotions", f.promotions)
	}
	f.role = "/primary"
	if status := f.after(t, time.Minute, true); status.Phase != bestgresv1.StandbyPromoted || strings.Join(steps, " ") != "leave lift" {
		t.Errorf("after %v got %+v", steps, status)
	}
	// Replicas have the setting too
	f.role = "/replica"
	if f.after(t, time.Minute, true); strings.Join(steps, " ") != "leave lift lift" {
		t.Errorf("steps were %v", steps)
	}
}

func TestSegmentNumber(t *testing.T) {
	for _, c := range []struct {
		name string
		size int64
		want int64
	}{
		{"000000010000000000000004", 16 << 20, 4},
		{"0000000A0000000200000003", 16 << 20, 2*256 + 3},
		{"000000010000000100000001", 1 << 30, 5},
	} {
		if got, err := topology.SegmentNumber(c.name, c.size); err != nil || got != c.want {
			t.Errorf("%s: got %d, %v", c.name, got, err)
		}
	}
	if _, err := topology.SegmentNumber("00000002.history", 16<<20); err == nil {
		t.Error("a history file was accepted")
	}
}

func TestOwnAddressesNameTheGroup(t *testing.T) {
	pod := func(group, address string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{topology.GroupLabel: group}}, Status: corev1.PodStatus{PodIP: address}}
	}
	got := ownAddresses([]corev1.Pod{pod("0", "10.244.0.13"), pod("1", "10.244.0.22"), pod("1", ""), pod("2", "10.244.0.20")})
	if want := "0:10.244.0.13,1:10.244.0.22,2:10.244.0.20"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
