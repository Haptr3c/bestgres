package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	standbyPollInterval   = 5 * time.Second
	standbyStatusInterval = 30 * time.Second
	// standbyStuckAfter is how long WAL may wait in the repository without any progress
	standbyStuckAfter = 5 * time.Minute
)

// standbyRunner reports how far a standby cluster is and promotes it when asked. Every pod of the
// cluster runs it, but only the leader acts.
type standbyRunner struct {
	client.Client
	cluster    types.NamespacedName
	nextStatus time.Time
	// replayed is the last position seen, and since is when it was first seen
	replayed string
	since    time.Time

	// Replaced in tests
	pgbackrest func(args ...string) (string, error)
	query      func(ctx context.Context, database, sql string) (string, error)
	answersOK  func(path string) bool
	promote    func(ctx context.Context) error
	now        func() time.Time
}

func runStandbyLoop(c client.Client, clusterName string) {
	r := &standbyRunner{
		Client:     c,
		cluster:    types.NamespacedName{Name: clusterName, Namespace: namespace},
		pgbackrest: runPgbackrest,
		query:      queryPsql,
		answersOK:  patroniAnswersOK,
		promote:    leaveStandbyCluster,
		now:        time.Now,
	}
	for {
		done, err := r.step(context.Background())
		if err != nil {
			log.Printf("Standby: %v", err)
		}
		if done {
			return
		}
		time.Sleep(standbyPollInterval)
	}
}

// step returns true when the cluster is promoted, because nothing is left to do then.
func (r *standbyRunner) step(ctx context.Context) (bool, error) {
	primary := r.answersOK("/primary")
	if !primary && !r.answersOK("/standby-leader") {
		return false, nil
	}
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, r.cluster, bgCluster); err != nil {
		return false, fmt.Errorf("reading the cluster: %w", err)
	}

	if primary {
		if old := bgCluster.Status.Standby; old != nil && old.Phase == bestgresv1.StandbyPromoted {
			return true, nil
		}
		log.Println("Standby: promoted, this cluster accepts writes now")
		status := bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoted}
		if old := bgCluster.Status.Standby; old != nil {
			status.LastTransactionTime = old.LastTransactionTime
			status.ReplayedLSN = old.ReplayedLSN
		}
		now := metav1.NewTime(r.now())
		status.PromotionTime = &now
		err := r.patchStatus(ctx, bgCluster, status)
		return err == nil, err
	}

	phase := bestgresv1.StandbyFollowing
	if bgCluster.Spec.Standby != nil && bgCluster.Spec.Standby.Promote {
		// Nothing before this may depend on the repository, which can be gone. Postgres first
		// replays all WAL it can still get.
		if err := r.promote(ctx); err != nil {
			return false, fmt.Errorf("promoting: %w", err)
		}
		phase = bestgresv1.StandbyPromoting
	}
	if old := bgCluster.Status.Standby; old != nil && old.Phase == phase && r.now().Before(r.nextStatus) {
		return false, nil
	}
	r.nextStatus = r.now().Add(standbyStatusInterval)
	status, err := r.progress(ctx, phase)
	if err != nil {
		return false, err
	}
	return false, r.patchStatus(ctx, bgCluster, status)
}

const standbyProgressSQL = `
SELECT json_build_object(
  'lsn', pg_last_wal_replay_lsn(),
  'segment', div(pg_last_wal_replay_lsn() - '0/0', pg_size_bytes(current_setting('wal_segment_size'))),
  'segment_size', pg_size_bytes(current_setting('wal_segment_size')),
  'last_transaction', floor(extract(epoch FROM pg_last_xact_replay_timestamp())))`

// progress compares the position of this standby with the WAL in the repository.
func (r *standbyRunner) progress(ctx context.Context, phase bestgresv1.StandbyPhase) (bestgresv1.StandbyStatus, error) {
	status := bestgresv1.StandbyStatus{Phase: phase}
	output, err := r.query(ctx, "postgres", standbyProgressSQL)
	if err != nil {
		return status, fmt.Errorf("reading the replay position: %w", err)
	}
	position := struct {
		LSN             string `json:"lsn"`
		Segment         int64  `json:"segment"`
		SegmentSize     int64  `json:"segment_size"`
		LastTransaction int64  `json:"last_transaction"`
	}{}
	if err := json.Unmarshal([]byte(output), &position); err != nil {
		return status, fmt.Errorf("parsing the replay position: %w", err)
	}
	status.ReplayedLSN = position.LSN
	status.LastTransactionTime = unixTime(position.LastTransaction)
	if position.LSN != r.replayed {
		r.replayed, r.since = position.LSN, r.now()
	}
	if phase != bestgresv1.StandbyFollowing {
		return status, nil
	}

	output, err = r.pgbackrest("--config="+pgbackrest.RestoreConfigPath, "--output=json", "--log-level-console=warn", "info")
	if err != nil {
		status.Message = fmt.Sprintf("cannot read the source's backup repository: %v", err)
		return status, nil
	}
	info, err := parseInfo(output)
	if err != nil {
		status.Message = fmt.Sprintf("cannot read the source's backup repository: %v", err)
		return status, nil
	}
	if len(info.Archive) == 0 || info.Archive[len(info.Archive)-1].Max == "" {
		status.Message = "the source's backup repository has no WAL"
		return status, nil
	}
	newest, err := segmentNumber(info.Archive[len(info.Archive)-1].Max, position.SegmentSize)
	if err != nil {
		return status, err
	}
	// The replay position is after the last applied record, so in the first segment still missing
	status.PendingSegments = max(newest+1-position.Segment, 0)
	if status.PendingSegments > 0 && r.now().Sub(r.since) >= standbyStuckAfter {
		status.Message = "the WAL in the repository cannot be applied; the database log has the cause. " +
			"If WAL is missing, or the source lost changes in a failover that the standby already had, create a new standby"
	}
	return status, nil
}

// segmentNumber returns the position of a WAL segment, counted in segments. The first eight digits
// of its name are the timeline.
func segmentNumber(name string, segmentSize int64) (int64, error) {
	if len(name) != 24 || segmentSize <= 0 {
		return 0, fmt.Errorf("unexpected WAL segment %q of %d bytes", name, segmentSize)
	}
	high, err := strconv.ParseInt(name[8:16], 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected WAL segment %q: %w", name, err)
	}
	low, err := strconv.ParseInt(name[16:], 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected WAL segment %q: %w", name, err)
	}
	return high*((1<<32)/segmentSize) + low, nil
}

func (r *standbyRunner) patchStatus(ctx context.Context, bgCluster *bestgresv1.BGCluster, status bestgresv1.StandbyStatus) error {
	if equality.Semantic.DeepEqual(&status, bgCluster.Status.Standby) {
		return nil
	}
	before := bgCluster.DeepCopy()
	bgCluster.Status.Standby = &status
	if bgCluster.Status.Nodes == nil {
		bgCluster.Status.Nodes = []string{}
	}
	if err := r.Status().Patch(ctx, bgCluster, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("updating the standby status: %w", err)
	}
	return nil
}

// leaveStandbyCluster makes this an ordinary cluster in Patroni's configuration. Patroni then
// promotes the leader. Doing it again changes nothing.
func leaveStandbyCluster(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, "http://localhost:8008/config",
		strings.NewReader(`{"standby_cluster": null}`))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 500))
		return fmt.Errorf("Patroni answered %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	return nil
}
