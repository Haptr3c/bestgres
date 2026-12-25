package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"bestgres/topology"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	restorePointPollInterval = 5 * time.Second
	restorePointRetryDelay   = 30 * time.Second
	// restorePointArchiveTimeout is how long WAL may take to reach the backup repository
	restorePointArchiveTimeout = 5 * time.Minute

	// A WAL file name starts with the timeline, in hexadecimal
	walTimelineLength = 8
	walNameLength     = 24
)

// restorePointRunner makes BGRestorePoints while this pod is the primary of the coordinator.
type restorePointRunner struct {
	client.Client
	sharded    types.NamespacedName
	database   string
	retryAfter time.Time

	// Replaced in tests
	query     func(ctx context.Context, database, sql string) (string, error)
	isPrimary func() bool
	sleep     func(time.Duration)
	publish   func(point *topology.StandbyPoint, position topology.LSN) error
}

func runRestorePointLoop(c client.Client, coordinator *bestgresv1.BGCluster) {
	r := &restorePointRunner{
		Client:    c,
		sharded:   types.NamespacedName{Name: coordinator.Labels[bgClusterPartOfLabel], Namespace: namespace},
		database:  coordinator.Annotations[topology.DatabaseAnnotation],
		query:     queryPsql,
		isPrimary: func() bool { return patroniAnswersOK("/primary") },
		sleep:     time.Sleep,
		publish:   publishStandbyPoint,
	}
	for {
		if err := r.step(context.Background()); err != nil {
			log.Printf("Restore point: %v", err)
		}
		time.Sleep(restorePointPollInterval)
	}
}

func (r *restorePointRunner) step(ctx context.Context) error {
	if time.Now().Before(r.retryAfter) || !r.isPrimary() {
		return nil
	}
	list := &bestgresv1.BGRestorePointList{}
	if err := r.List(ctx, list, client.InNamespace(r.sharded.Namespace)); err != nil {
		return fmt.Errorf("listing restore points: %w", err)
	}
	points := []*bestgresv1.BGRestorePoint{}
	for i := range list.Items {
		if list.Items[i].Spec.BGShardedCluster == r.sharded.Name && list.Items[i].DeletionTimestamp.IsZero() {
			points = append(points, &list.Items[i])
		}
	}
	sort.SliceStable(points, func(i, j int) bool {
		return points[i].CreationTimestamp.Before(&points[j].CreationTimestamp)
	})
	for _, point := range points {
		if point.Status.Phase == bestgresv1.RestorePointCompleted {
			continue
		}
		err := r.make(ctx, point)
		if err == nil {
			return nil
		}
		r.retryAfter = time.Now().Add(restorePointRetryDelay)
		return r.patch(ctx, point, bestgresv1.BGRestorePointStatus{Phase: bestgresv1.RestorePointPending, Message: err.Error()})
	}
	return r.prune(ctx, points)
}

// make creates the restore point in the WAL of every member. After an error it has to start over
// under a new name. A restore stops at the first point with the name, and an attempt that was
// interrupted may have reached only some of the members.
func (r *restorePointRunner) make(ctx context.Context, point *bestgresv1.BGRestorePoint) error {
	members, err := r.members(ctx)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%.40s-%d", point.Name, time.Now().UnixNano())
	// Must happen before the restore point is made, so that the backups are older than it
	restore, err := restoreSpecs(members, name)
	if err != nil {
		return err
	}
	if err := r.checkGroups(ctx, len(members)); err != nil {
		return err
	}
	standby, err := r.startStandbyPoint(ctx, name, members)
	if err != nil {
		return err
	}

	// Transactions that ended before this are certainly included
	now := metav1.Now()
	log.Printf("Creating restore point %s", name)
	// Citus holds back commits that span several nodes while it does this
	output, err := r.query(ctx, r.database, "SELECT citus_create_restore_point("+quoteLiteral(name)+")")
	if err != nil {
		return fmt.Errorf("creating the restore point: %w", err)
	}
	position, err := topology.ParseLSN(output)
	if err != nil {
		return err
	}
	if err := r.patch(ctx, point, bestgresv1.BGRestorePointStatus{Phase: bestgresv1.RestorePointArchiving, Time: &now}); err != nil {
		return err
	}
	// A worker that joined in the meantime is not part of it
	if err := r.checkGroups(ctx, len(members)); err != nil {
		return err
	}
	if err := r.waitForArchive(ctx, standby); err != nil {
		return err
	}
	specs := append([]*bestgresv1.RestoreSpec{}, &restore.Coordinator)
	for i := range restore.Workers {
		specs = append(specs, &restore.Workers[i])
	}
	for group, spec := range specs {
		// A later failover can start a newer timeline from before the restore point
		if spec.TargetTimeline, err = strconv.ParseInt(standby.Members[group].Timeline, 16, 64); err != nil {
			return fmt.Errorf("Citus group %d: unexpected timeline: %w", group, err)
		}
	}
	// A standby in another region can only learn about it through the bucket
	standby.Time = now.Time
	if err := r.publish(standby, position); err != nil {
		return fmt.Errorf("announcing the restore point to standbys: %w", err)
	}
	return r.patch(ctx, point, bestgresv1.BGRestorePointStatus{
		Phase: bestgresv1.RestorePointCompleted, Time: &now, Restore: restore,
	})
}

// members returns the coordinator and the workers, in the order of their Citus groups.
func (r *restorePointRunner) members(ctx context.Context) ([]*bestgresv1.BGCluster, error) {
	sharded := &bestgresv1.BGShardedCluster{}
	if err := r.Get(ctx, r.sharded, sharded); err != nil {
		return nil, fmt.Errorf("reading the sharded cluster: %w", err)
	}
	names := []string{topology.CoordinatorName(sharded.Name)}
	for index := 0; index < int(sharded.Spec.Shards); index++ {
		names = append(names, topology.WorkerName(sharded.Name, index))
	}
	members := []*bestgresv1.BGCluster{}
	for _, name := range names {
		member := &bestgresv1.BGCluster{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: r.sharded.Namespace}, member); err != nil {
			return nil, fmt.Errorf("reading the cluster: %w", err)
		}
		members = append(members, member)
	}
	return members, nil
}

// restoreSpecs describes how to restore every member, from the newest backup it has now.
func restoreSpecs(members []*bestgresv1.BGCluster, target string) (*bestgresv1.ShardedRestoreSpec, error) {
	specs := []bestgresv1.RestoreSpec{}
	for _, member := range members {
		status := member.Status.Backup
		switch {
		case member.Spec.Backup == nil:
			return nil, fmt.Errorf("backups are not turned on for %s", member.Name)
		case status == nil || status.LastBackup == "":
			return nil, fmt.Errorf("%s has no backup yet", member.Name)
		case !status.Archiving:
			return nil, fmt.Errorf("%s is not archiving: %s", member.Name, status.Message)
		}
		spec := bestgresv1.RestoreSpec{
			Repository: *member.Spec.Backup.Repository.DeepCopy(), TargetName: target, BackupLabel: status.LastBackup,
		}
		spec.Repository.Path = pgbackrest.RepositoryPath(member)
		specs = append(specs, spec)
	}
	return &bestgresv1.ShardedRestoreSpec{Coordinator: specs[0], Workers: specs[1:]}, nil
}

// checkGroups makes sure that Citus knows exactly the members of the sharded cluster. Otherwise the
// restore point would miss a worker, or there would be shards on a worker that is not restored.
func (r *restorePointRunner) checkGroups(ctx context.Context, members int) error {
	output, err := r.query(ctx, r.database,
		"SELECT string_agg(groupid::text, ',' ORDER BY groupid) FROM pg_dist_node WHERE noderole = 'primary' AND isactive")
	if err != nil {
		return fmt.Errorf("reading the Citus nodes: %w", err)
	}
	want := []string{}
	for group := 0; group < members; group++ {
		want = append(want, fmt.Sprint(group))
	}
	if strings.TrimSpace(output) != strings.Join(want, ",") {
		return fmt.Errorf("waiting for workers to be added or removed")
	}
	return nil
}

// startStandbyPoint notes the WAL position of every member before the restore point is made.
func (r *restorePointRunner) startStandbyPoint(ctx context.Context, name string, members []*bestgresv1.BGCluster) (*topology.StandbyPoint, error) {
	size, err := r.query(ctx, r.database, "SELECT pg_size_bytes(current_setting('wal_segment_size'))")
	if err != nil {
		return nil, fmt.Errorf("reading the WAL file size: %w", err)
	}
	point := &topology.StandbyPoint{Name: name}
	if point.SegmentSize, err = strconv.ParseInt(strings.TrimSpace(size), 10, 64); err != nil {
		return nil, fmt.Errorf("unexpected WAL file size: %w", err)
	}
	positions, err := r.onAllNodes(ctx, len(members), "SELECT l || ' ' || pg_walfile_name(l) FROM pg_current_wal_insert_lsn() l")
	if err != nil {
		return nil, fmt.Errorf("reading the WAL positions: %w", err)
	}
	for group, member := range members {
		from, file, err := parsePosition(positions[group])
		if err != nil {
			return nil, err
		}
		point.Members = append(point.Members, topology.StandbyPosition{
			Path: pgbackrest.RepositoryPath(member), Timeline: file[:walTimelineLength], From: from,
		})
	}
	return point, nil
}

// parsePosition reads a WAL position followed by the name of its file.
func parsePosition(text string) (topology.LSN, string, error) {
	position, file, _ := strings.Cut(strings.TrimSpace(text), " ")
	lsn, err := topology.ParseLSN(position)
	if err == nil && !walFileName.MatchString(file) {
		err = fmt.Errorf("unexpected WAL file name %q", file)
	}
	return lsn, file, err
}

// waitForArchive waits until all WAL written so far, and so the restore point, is in the backup
// repository of every member. It adds the end of that WAL to the point.
func (r *restorePointRunner) waitForArchive(ctx context.Context, point *topology.StandbyPoint) error {
	members := len(point.Members)
	switched, err := r.onAllNodes(ctx, members, "SELECT l || ' ' || pg_walfile_name(l) FROM pg_switch_wal() l")
	if err != nil {
		return fmt.Errorf("finishing the WAL file: %w", err)
	}
	written := map[int]string{}
	for group := range point.Members {
		member := &point.Members[group]
		if member.To, written[group], err = parsePosition(switched[group]); err != nil {
			return err
		}
		if !strings.HasPrefix(written[group], member.Timeline) {
			// The new primary may not have received the restore point
			return fmt.Errorf("Citus group %d: there was a failover", group)
		}
	}
	for start := time.Now(); ; r.sleep(2 * time.Second) {
		archived, err := r.onAllNodes(ctx, members, "SELECT last_archived_wal FROM pg_stat_archiver")
		if err != nil {
			return fmt.Errorf("reading the archiving status: %w", err)
		}
		waiting := -1
		for group := 0; group < members; group++ {
			done, err := walArchived(written[group], archived[group])
			if err != nil {
				return fmt.Errorf("Citus group %d: %w", group, err)
			}
			if !done {
				waiting = group
			}
		}
		if waiting < 0 {
			return nil
		}
		if time.Since(start) > restorePointArchiveTimeout {
			return fmt.Errorf("the WAL of Citus group %d did not reach the backup repository in time", waiting)
		}
	}
}

// onAllNodes runs a query with one result on every member, and returns the results by Citus group.
func (r *restorePointRunner) onAllNodes(ctx context.Context, members int, sql string) (map[int]string, error) {
	output, err := r.query(ctx, r.database, "SELECT json_object_agg(n.groupid, json_build_object('success', r.success, 'result', r.result))"+
		" FROM run_command_on_all_nodes("+quoteLiteral(sql)+") r JOIN pg_dist_node n USING (nodeid)")
	if err != nil {
		return nil, err
	}
	nodes := map[int]struct {
		Success bool   `json:"success"`
		Result  string `json:"result"`
	}{}
	if err := json.Unmarshal([]byte(output), &nodes); err != nil {
		return nil, fmt.Errorf("unexpected answer %q: %w", output, err)
	}
	results := map[int]string{}
	for group := 0; group < members; group++ {
		node, found := nodes[group]
		if !found || !node.Success {
			return nil, fmt.Errorf("Citus group %d did not answer: %s", group, node.Result)
		}
		results[group] = node.Result
	}
	return results, nil
}

// walArchived tells whether a WAL file is archived, given the name of the last file that was. WAL is
// archived in order, but the last file can also be a timeline history or a backup label.
func walArchived(file, last string) (bool, error) {
	if len(last) < walNameLength {
		return false, nil
	}
	if last[:walTimelineLength] != file[:walTimelineLength] || strings.HasSuffix(last, ".partial") {
		// The old primary may have been lost before it archived the file
		return false, fmt.Errorf("there was a failover")
	}
	return last[:walNameLength] >= file[:walNameLength], nil
}

// prune deletes scheduled restore points when a backup they need has expired.
func (r *restorePointRunner) prune(ctx context.Context, points []*bestgresv1.BGRestorePoint) error {
	members, err := r.members(ctx)
	if err != nil {
		return err
	}
	earliest := map[string]*metav1.Time{}
	for _, member := range members {
		if member.Status.Backup != nil {
			earliest[member.Status.Backup.Path] = member.Status.Backup.EarliestRestoreTime
		}
	}
	for _, point := range points {
		restore := point.Status.Restore
		if point.Labels[bestgresv1.ScheduledRestorePointLabel] != "true" || restore == nil || point.Status.Time == nil {
			continue
		}
		// Points of a deleted cluster with the same name have other paths and are kept
		for _, spec := range append([]bestgresv1.RestoreSpec{restore.Coordinator}, restore.Workers...) {
			if since := earliest[spec.Repository.Path]; since != nil && point.Status.Time.Before(since) {
				log.Printf("Deleting restore point %s, because its backups have expired", point.Name)
				if err := r.Delete(ctx, point); client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("deleting restore point %s: %w", point.Name, err)
				}
				break
			}
		}
	}
	return nil
}

func (r *restorePointRunner) patch(ctx context.Context, point *bestgresv1.BGRestorePoint, status bestgresv1.BGRestorePointStatus) error {
	before := point.DeepCopy()
	point.Status = status
	if err := r.Status().Patch(ctx, point, client.MergeFrom(before)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("updating restore point %s: %w", point.Name, err)
	}
	return nil
}

// liftCitusFence lets a restored member connect to the others, see pgbackrest.RestoreCommand. By
// now post_init.py has removed the addresses of the source's members. Every pod does this, because
// a replica that is copied early has the settings too. Unlike most statements, ALTER SYSTEM works
// on a replica.
func liftCitusFence(ctx context.Context, query func(ctx context.Context, database, sql string) (string, error)) error {
	settings, err := query(ctx, "postgres", "SELECT current_setting('citus.node_conninfo')")
	if err != nil || !strings.Contains(settings, pgbackrest.CitusFenceMarker) {
		return err
	}
	if _, err := query(ctx, "postgres", `ALTER SYSTEM RESET citus.node_conninfo;
ALTER SYSTEM RESET citus.enable_ddl_propagation;
ALTER SYSTEM RESET citus.node_connection_timeout`); err != nil {
		return err
	}
	// Daemons that started just before the first reload can miss it or not be listed yet
	for i := 0; i < 5; i++ {
		_, err = query(ctx, "postgres", reloadCitus)
	}
	return err
}

// reloadCitus applies changed settings to all processes. The daemon that sends the addresses of the
// nodes to the workers never reloads its settings, and retries until it succeeds. Citus starts a new
// one when it is terminated.
const reloadCitus = `SELECT pg_reload_conf();
SELECT pg_sleep(1);
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'Citus Metadata Sync Daemon'`
