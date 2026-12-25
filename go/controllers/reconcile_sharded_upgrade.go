package controllers

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/topology"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// upgradePhases is the way through a successful upgrade
var upgradePhases = []bestgresv1.UpgradePhase{
	bestgresv1.UpgradeChecking, bestgresv1.UpgradeChecked, bestgresv1.UpgradePreparing, bestgresv1.UpgradePrepared, bestgresv1.UpgradeQuiescing,
	bestgresv1.UpgradeStopping, bestgresv1.UpgradeConverting, bestgresv1.UpgradeConverted, bestgresv1.UpgradeSwitching,
	bestgresv1.UpgradeStarting, bestgresv1.UpgradeStarted, bestgresv1.UpgradeFinishing, bestgresv1.UpgradeCompleted,
}

// nextPhase leaves out the phases in which only the members of a sharded cluster wait for each other
func nextPhase(bgCluster *bestgresv1.BGCluster, sharded, standalone bestgresv1.UpgradePhase) bestgresv1.UpgradePhase {
	if _, isMember := citusGroup(bgCluster); isMember {
		return sharded
	}
	return standalone
}

// reachedPhase tells whether a member is at least that far in the upgrade to the image. A member that
// runs the image already, because it is new, has nothing left to do.
func reachedPhase(member *bestgresv1.BGCluster, image string, phase bestgresv1.UpgradePhase) bool {
	upgrade := member.Status.Upgrade
	if !upgradeRunning(member) {
		wanted := wantedImage(member.Spec.Image)
		return cmp.Or(member.Status.Image, wanted) == image && wanted == image
	}
	return upgrade.Image == image && slices.Index(upgradePhases, upgrade.Phase) >= slices.Index(upgradePhases, phase)
}

// closedForUpgrade tells whether clients are kept out of a member of a sharded cluster
func closedForUpgrade(bgCluster *bestgresv1.BGCluster) bool {
	if _, sharded := citusGroup(bgCluster); !sharded || !upgradeRunning(bgCluster) || bgCluster.Status.Upgrade.MajorVersion == 0 {
		return false
	}
	image := bgCluster.Status.Upgrade.Image
	return reachedPhase(bgCluster, image, bestgresv1.UpgradeQuiescing) && !reachedPhase(bgCluster, image, bestgresv1.UpgradeFinishing)
}

// upgradeTogether makes the members of a sharded cluster change to a new major version together,
// because they cannot work with each other in between, and one of them alone cannot go back:
//
//	Checked      wait until all members can use the new image
//	Prepared     wait until all members are prepared. Clients can work until then, however long it takes
//	Quiescing    wait until all members are closed to clients. Then a Job on the coordinator ends what is
//	             left of distributed transactions
//	Converted    wait until all members are converted. If one failed, all roll back
//	Started      wait until all members run before clients come back
//
// Only this controller changes these phases, one BGCluster at a time, and it reads them from the API
// server. A member that gives up before its conversion becomes Failed, and all others follow, because none
// goes on from Converted without it. So a member that has seen all others in Converted can rely on them not
// going back. waiting is true if this member cannot do its next step.
func (r *BGClusterReconciler) upgradeTogether(ctx context.Context, bgCluster *bestgresv1.BGCluster) (message string, waiting bool, err error) {
	if _, sharded := citusGroup(bgCluster); !sharded || !upgradeRunning(bgCluster) || bgCluster.Status.Upgrade.MajorVersion == 0 {
		return "", false, nil
	}
	upgrade := bgCluster.Status.Upgrade
	members := &bestgresv1.BGClusterList{}
	if err := r.uncached().List(ctx, members, client.InNamespace(bgCluster.Namespace),
		client.MatchingLabels{bgClusterPartOfLabel: bgCluster.Labels[bgClusterPartOfLabel]}); err != nil {
		return "", false, err
	}

	lost, behind, notStarted, started, closing := "", "", "", false, false
	for i := range members.Items {
		member := &members.Items[i]
		if member.UID == bgCluster.UID {
			continue
		}
		started = started || upgradeRunning(member) && reachedPhase(member, upgrade.Image, bestgresv1.UpgradePreparing)
		closing = closing || upgradeRunning(member) && reachedPhase(member, upgrade.Image, bestgresv1.UpgradeQuiescing)
		if other := member.Status.Upgrade; other != nil && other.Image == upgrade.Image &&
			(other.Phase == bestgresv1.UpgradeFailed || other.Phase == bestgresv1.UpgradeRollingBack) {
			lost = member.Name + ": " + cmp.Or(other.Failure, other.Message)
		} else if !reachedPhase(member, upgrade.Image, bestgresv1.UpgradeChecked) && upgrade.Phase != bestgresv1.UpgradeChecked {
			lost = member.Name + " no longer takes part" // It failed, and was already told to go back to the old image
		}
		// One that is done can already have the next image, so look only for those that still upgrade
		if other := member.Status.Upgrade; upgradeRunning(member) && other.Image == upgrade.Image && !reachedPhase(member, upgrade.Image, bestgresv1.UpgradeStarted) {
			notStarted = member.Name
		}
		if behind == "" && !reachedPhase(member, upgrade.Image, upgrade.Phase) {
			behind = member.Name
		}
	}

	fail := func() (string, bool, error) {
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("not upgraded, because of %s. To try again, set all images to %s and back", lost, bgCluster.Status.Image), true, nil
	}
	switch upgrade.Phase {
	case bestgresv1.UpgradeChecked:
		if wantedImage(bgCluster.Spec.Image) != upgrade.Image {
			return "", false, nil // The others notice that this one no longer takes part
		}
		if lost != "" {
			return fail()
		}
		if started {
			return "", false, nil // The others found that all are ready
		}
		if behind != "" {
			return fmt.Sprintf("waiting for %s to be ready for the image %s", behind, upgrade.Image), true, nil
		}
		report, err := readReport(ctx, r.Client, bgCluster.Namespace, bgCluster.Labels[bgClusterPartOfLabel])
		if err != nil {
			return "", false, err
		}
		if report == nil {
			return "waiting for the coordinator to report", true, nil
		}
		if report.Rebalance != nil && report.Rebalance.IsActive() {
			return "waiting for the shard rebalance to finish", true, nil
		}
	case bestgresv1.UpgradePreparing:
		if lost != "" {
			return fail()
		}
	case bestgresv1.UpgradePrepared:
		if lost != "" {
			return fail()
		}
		if wantedImage(bgCluster.Spec.Image) != upgrade.Image {
			return "", false, nil
		}
		// The first one that sees all others prepared goes ahead. From then on clients are kept out, so
		// nobody may wait or go back to Preparing. A problem that comes up now ends the upgrade.
		if !closing {
			if problem, _, err := r.leaderChanged(ctx, bgCluster); err != nil {
				return "", false, err
			} else if problem != "" {
				upgrade.Phase, upgrade.LeaderTerm = bestgresv1.UpgradePreparing, ""
				return "preparing again, because " + problem, true, nil
			}
			if behind != "" {
				return "waiting for " + behind + " to be prepared", true, nil
			}
		}
		upgrade.Phase = bestgresv1.UpgradeQuiescing
		return "keeping clients out", true, nil
	case bestgresv1.UpgradeQuiescing:
		if lost != "" {
			return fail()
		}
		if wantedImage(bgCluster.Spec.Image) != upgrade.Image {
			return "", false, nil
		}
		if problem, _, err := r.leaderChanged(ctx, bgCluster); err != nil {
			return "", false, err
		} else if problem != "" {
			return endUpgrade(bgCluster, problem), true, nil
		}
		if group, _ := citusGroup(bgCluster); group == topology.CoordinatorGroup && behind != "" {
			return "waiting for " + behind + " to keep clients out", true, nil
		}
	case bestgresv1.UpgradeStopping:
		if lost != "" {
			return fail()
		}
	case bestgresv1.UpgradeConverted:
		if lost != "" {
			upgrade.Phase = bestgresv1.UpgradeRollingBack
			upgrade.Failure = lost
			return "rolling back: " + lost, true, nil
		}
		if behind != "" {
			return "waiting for " + behind + " to be converted", true, nil
		}
	case bestgresv1.UpgradeStarted:
		if notStarted != "" {
			return "waiting for " + notStarted + " to start", true, nil
		}
	}
	return "", false, nil
}

// quiesce ends distributed transactions, which pg_upgrade cannot take over. The Job on the
// coordinator does it for all members.
func (r *BGClusterReconciler) quiesce(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	upgrade := bgCluster.Status.Upgrade
	if group, _ := citusGroup(bgCluster); group != topology.CoordinatorGroup {
		coordinator := &bestgresv1.BGCluster{}
		key := client.ObjectKey{Name: topology.CoordinatorName(bgCluster.Labels[bgClusterPartOfLabel]), Namespace: bgCluster.Namespace}
		if err := r.uncached().Get(ctx, key, coordinator); err != nil {
			return "", err
		}
		if !reachedPhase(coordinator, upgrade.Image, bestgresv1.UpgradeStopping) {
			return "waiting for distributed transactions to end", nil
		}
		upgrade.Phase = bestgresv1.UpgradeStopping
		return "stopping all instances", nil
	}
	job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpQuiesce)
	if err != nil || job.running {
		return "waiting for distributed transactions to end" + job.problem, err
	}
	if job.failed {
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("not upgraded: %s. To try again, set all images to %s and back", job.result.Message, bgCluster.Status.Image), nil
	}
	upgrade.Phase = bestgresv1.UpgradeStopping
	return "stopping all instances", nil
}
