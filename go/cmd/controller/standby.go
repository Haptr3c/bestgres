package controller

import (
	"context"
	"encoding/json"
	"errors"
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
	// standbyRetriedAfter is long enough for the startup process to try again to get more WAL. It does
	// that every 5 seconds (wal_retrieve_retry_interval).
	standbyRetriedAfter = 12 * time.Second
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
	// complete is the position at which nothing was missing in the repository, and completeSince is when
	// that was first seen
	complete      string
	completeSince time.Time
	// left is set once Patroni was told to promote the cluster
	left bool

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
		pgbackrest: querySourceRepository,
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
			if old.Message == forcedMessage {
				status.Message = old.Message
			}
		}
		now := metav1.NewTime(r.now())
		status.PromotionTime = &now
		err := r.patchStatus(ctx, bgCluster, status)
		return err == nil, err
	}

	if spec := bgCluster.Spec.Standby; spec != nil && spec.Promote {
		return false, r.promoteWhenComplete(ctx, bgCluster, spec.Force)
	}
	if old := bgCluster.Status.Standby; old != nil && old.Phase == bestgresv1.StandbyFollowing && r.now().Before(r.nextStatus) {
		return false, nil
	}
	r.nextStatus = r.now().Add(standbyStatusInterval)
	position, err := r.position(ctx)
	if err != nil {
		return false, err
	}
	status := position.status(bestgresv1.StandbyFollowing)
	if err := r.compare(position, &status); err != nil {
		status.Message = fmt.Sprintf("cannot read the source's backup repository: %v", err)
	}
	return false, r.patchStatus(ctx, bgCluster, status)
}

// forcedMessage stays in the status of a cluster that was promoted without all changes
const forcedMessage = "promoted with force, so changes that were only in the source's backup repository are missing"

// promoteWhenComplete promotes the cluster when it has applied everything in the repository.
//
// PostgreSQL cannot be trusted with that. During a promotion it takes any error of the
// restore_command as the end of the WAL, also when the repository was only unreachable for a moment.
// The replicas need everything too. They cannot get the source's WAL any more after the promotion
// starts, so if the leader failed then, one of them would take over with what it has.
func (r *standbyRunner) promoteWhenComplete(ctx context.Context, bgCluster *bestgresv1.BGCluster, force bool) error {
	if r.left {
		return nil // Patroni is promoting it
	}
	status := bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoting}
	position, err := r.position(ctx)
	if err == nil {
		status = position.status(bestgresv1.StandbyPromoting)
		status.Message, err = r.missing(position)
	}
	if err != nil {
		status.Message = fmt.Sprintf("the promotion waits, because it is not known whether all changes are applied: %v. "+
			"If the backup repository is lost, set standby.force", err)
	}
	if status.Message != "" && force {
		status.Message = forcedMessage
	}
	if err := r.patchStatus(ctx, bgCluster, status); err != nil {
		return err
	}
	if status.Message != "" && !force {
		return nil
	}
	if err := r.promote(ctx); err != nil {
		return fmt.Errorf("promoting: %w", err)
	}
	r.left = true
	return nil
}

// missing returns what still has to be applied before a promotion, or nothing.
func (r *standbyRunner) missing(position *standbyPosition) (string, error) {
	stuck := ""
	if r.now().Sub(r.since) >= standbyStuckAfter {
		stuck = ". There is no progress; the database log has the cause. To promote without these changes, set standby.force"
	}
	complete, since := r.complete, r.completeSince
	r.complete = "" // unless the checks below succeed
	if !position.Waiting {
		return "the promotion waits until all changes in the backup repository are applied" + stuck, nil
	}
	// The segment that has the replay position is read again on every try, unless the position is at its start
	next := position.Segment
	if position.Offset > 0 {
		next++
	}
	found, err := r.inRepository(next, position.SegmentSize)
	if err != nil {
		return "", err
	}
	if found {
		return "the promotion waits until all changes in the backup repository are applied" + stuck, nil
	}
	// A leader that was a replica until now may have only a part of the current segment. If it could not
	// read the rest, for example because the repository was unreachable, it has to try that again first.
	if complete != position.LSN {
		since = r.now()
	}
	r.complete, r.completeSince = position.LSN, since
	if r.now().Sub(r.completeSince) < standbyRetriedAfter {
		return "the promotion waits a few seconds to be sure that all changes are applied", nil
	}
	if position.Behind > 0 {
		return fmt.Sprintf("the promotion waits for %d replicas to catch up", position.Behind) + stuck, nil
	}
	return "", nil
}

// inRepository tells whether the repository has a WAL segment, on any timeline.
func (r *standbyRunner) inRepository(segment, segmentSize int64) (bool, error) {
	info, err := r.archive()
	if err != nil {
		return false, err
	}
	perDirectory := (int64(1) << 32) / segmentSize
	directory := fmt.Sprintf("%08X", segment/perDirectory)
	file := fmt.Sprintf("%s%08X-", directory, segment%perDirectory)
	root := "archive/" + pgbackrest.Stanza + "/" + info.ID
	output, err := r.pgbackrest("repo-ls", root)
	if err != nil {
		return false, err
	}
	for _, name := range strings.Fields(output) {
		if len(name) != 16 || !strings.HasSuffix(name, directory) {
			continue
		}
		files, err := r.pgbackrest("repo-ls", root+"/"+name)
		if err != nil {
			return false, err
		}
		for _, f := range strings.Fields(files) {
			if strings.HasPrefix(f, name[:8]+file) {
				return true, nil
			}
		}
	}
	return false, nil
}

// archive returns the newest WAL archive in the repository.
func (r *standbyRunner) archive() (*archiveInfo, error) {
	output, err := r.pgbackrest("--output=json", "info")
	if err != nil {
		return nil, err
	}
	info, err := parseInfo(output)
	if err != nil {
		return nil, err
	}
	if len(info.Archive) == 0 || info.Archive[len(info.Archive)-1].Max == "" {
		return nil, errors.New("it has no WAL")
	}
	return &info.Archive[len(info.Archive)-1], nil
}

// While the startup process has nothing to replay, it runs the restore_command again and again with a
// pause in between.
const standbyPositionSQL = `
SELECT json_build_object(
  'lsn', lsn,
  'segment', div(lsn - '0/0', size),
  'offset', mod(lsn - '0/0', size),
  'segment_size', size,
  'last_transaction', floor(extract(epoch FROM pg_last_xact_replay_timestamp())),
  'waiting', EXISTS (SELECT FROM pg_stat_activity WHERE backend_type = 'startup'
    AND wait_event IN ('RecoveryRetrieveRetryInterval', 'RestoreCommand')),
  'behind', (SELECT count(*) FROM pg_stat_replication WHERE state <> 'backup' AND (replay_lsn < lsn) IS NOT FALSE))
FROM (SELECT pg_last_wal_replay_lsn() AS lsn, pg_size_bytes(current_setting('wal_segment_size')) AS size) p`

// standbyPosition is how far the leader of a standby has replayed
type standbyPosition struct {
	LSN             string `json:"lsn"`
	Segment         int64  `json:"segment"`
	Offset          int64  `json:"offset"` // in the segment
	SegmentSize     int64  `json:"segment_size"`
	LastTransaction int64  `json:"last_transaction"`
	// Waiting means that it has replayed all WAL it could get
	Waiting bool `json:"waiting"`
	// Behind is the number of replicas that have replayed less
	Behind int `json:"behind"`
}

func (p *standbyPosition) status(phase bestgresv1.StandbyPhase) bestgresv1.StandbyStatus {
	return bestgresv1.StandbyStatus{Phase: phase, ReplayedLSN: p.LSN, LastTransactionTime: unixTime(p.LastTransaction)}
}

func (r *standbyRunner) position(ctx context.Context) (*standbyPosition, error) {
	output, err := r.query(ctx, "postgres", standbyPositionSQL)
	if err != nil {
		return nil, fmt.Errorf("reading the replay position: %w", err)
	}
	position := &standbyPosition{}
	if err := json.Unmarshal([]byte(output), position); err != nil {
		return nil, fmt.Errorf("parsing the replay position: %w", err)
	}
	if position.LSN != r.replayed {
		r.replayed, r.since = position.LSN, r.now()
	}
	return position, nil
}

// compare adds to the status how far the standby is behind the repository.
func (r *standbyRunner) compare(position *standbyPosition, status *bestgresv1.StandbyStatus) error {
	archive, err := r.archive()
	if err != nil {
		return err
	}
	newest, err := segmentNumber(archive.Max, position.SegmentSize)
	if err != nil {
		return err
	}
	// The replay position is after the last applied record, so in the first segment still missing
	status.PendingSegments = max(newest+1-position.Segment, 0)
	if status.PendingSegments > 0 && r.now().Sub(r.since) >= standbyStuckAfter {
		status.Message = "the WAL in the repository cannot be applied; the database log has the cause. " +
			"If WAL is missing, or the source lost changes in a failover that the standby already had, create a new standby"
	}
	return nil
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
