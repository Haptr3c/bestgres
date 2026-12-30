package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// fault breaks something about the primary, or about what it depends on, and later repairs it.
// These reach into the nodes of a kind cluster, which are containers on this machine.
type fault struct {
	name string
	// shared faults hit every database in the Kubernetes cluster, not only the one under test
	shared bool
	// replica faults hit the first replica instead of the primary
	replica bool
	// moves faults first move shards to the member, so they need a sharded cluster
	moves bool
	// special faults need volumes from volumes.sh, rotating passwords or Vault, so they only run when asked for
	special bool
	hold    time.Duration
	inject  func(p pod) error
	heal    func(p pod) error
	// after has to succeed once the cluster has recovered
	after func(p pod) error
}

var faults = []fault{
	{name: "delete-primary", inject: func(p pod) error { // a clean shutdown, as in a node drain
		return run("kubectl", "delete", "pod", p.name, "--wait=false")
	}},
	{name: "kill-primary", inject: killContainer}, // like a power cut or an out-of-memory kill of the pod
	{name: "kill-postgres", inject: func(p pod) error {
		// The postmaster is the one Postgres process whose parent is not Postgres
		return inPod(p, `for f in $(pids); do n=$(cat /proc/$f/comm); pp=$(awk '/^PPid/{print $2}' /proc/$f/status);
			[ "$n" = postgres ] && [ "$(cat /proc/$pp/comm)" != postgres ] && kill -9 $f; done 2>/dev/null`)
	}},
	// Longer than Patroni's 30 second lease, so that a replica takes over while the primary is stuck
	{name: "freeze-pod", hold: 50 * time.Second, inject: signalAll("STOP", ""), heal: signalAll("CONT", "")},
	// Postgres keeps running, but nobody is left to stop it when the lease ends
	{name: "freeze-patroni", hold: 60 * time.Second, inject: signalAll("STOP", "patroni"), heal: signalAll("CONT", "patroni")},
	{name: "kill-patroni", hold: 5 * time.Second, inject: signalAll("KILL", "patroni")},
	// Clients still reach the primary in all network faults, which is the case that leads to two primaries
	{name: "cut-primary-off", hold: 60 * time.Second, inject: cut("peers", "api"), heal: mend},
	{name: "cut-primary-from-api", hold: 60 * time.Second, inject: cut("api"), heal: mend},
	{name: "cut-primary-from-replicas", hold: 60 * time.Second, inject: cut("peers"), heal: mend},
	// Long enough for the primary to give up on the replicas, which takes 60 seconds, and to go on alone
	// if its mode allows that. When it is then lost too, no replica may take over.
	{name: "lose-replicas-then-primary", hold: 45 * time.Second, inject: func(p pod) error {
		if err := cut("peers")(p); err != nil {
			return err
		}
		time.Sleep(85 * time.Second)
		return cut("api")(p)
	}, heal: mend},
	{name: "kill-replica", replica: true, inject: killContainer},
	{name: "freeze-replica", replica: true, hold: 40 * time.Second, inject: signalAll("STOP", ""), heal: signalAll("CONT", "")},
	// The rows of a moved shard reach the replicas of its new worker only just before the move ends
	{name: "move-shards-then-kill", moves: true, inject: moveShardsThen(killContainer)},
	{name: "move-shards-then-cut-off", moves: true, hold: 60 * time.Second, inject: moveShardsThen(cut("peers", "api")), heal: mend},
	{name: "api-server-down", shared: true, hold: 60 * time.Second, inject: stopAPI, heal: startAPIAndWatch},
	{name: "api-server-stalls", shared: true, inject: stallAPI, heal: resumeAPIAndWatch},
	// Without the API the primary goes on as long as the replicas answer it. Then it is lost too, and
	// finds a new primary when it comes back.
	{name: "api-down-then-kill", shared: true, inject: withoutAPI(killContainer)},
	{name: "api-down-then-cut-off", shared: true, hold: 60 * time.Second, inject: withoutAPI(cut("peers", "api")), heal: mend},
	{name: "api-down-then-freeze-pod", shared: true, hold: 50 * time.Second,
		inject: withoutAPI(signalAll("STOP", "")), heal: signalAll("CONT", "")},
	{name: "api-down-then-freeze-patroni", shared: true, hold: 50 * time.Second,
		inject: withoutAPI(signalAll("STOP", "patroni")), heal: signalAll("CONT", "patroni")},

	{name: "none", special: true, hold: 2 * time.Minute, inject: func(pod) error { return nil }},
	// The power is back at once, or only after a replica took over
	{name: "power-loss-primary", special: true, inject: onVictim(losePower), heal: powerOn},
	{name: "power-loss-primary-long", special: true, hold: 50 * time.Second, inject: onVictim(losePower), heal: powerOn},
	{name: "power-loss-replica", special: true, replica: true, inject: onVictim(losePower), heal: powerOn},
	{name: "power-loss-all", special: true, inject: onAll(losePower), heal: powerOn},
	{name: "power-loss-everything", special: true, moves: true, inject: onEverything(losePower), heal: powerOn},
	{name: "full-disk-primary", special: true, hold: 60 * time.Second, inject: onVictim(fillDisk), heal: healBroken(freeDisk)},
	{name: "full-log-primary", special: true, hold: 60 * time.Second, inject: onVictim(fillWithLog), heal: healBroken(freeDisk)},
	{name: "full-disk-replica", special: true, replica: true, hold: 60 * time.Second, inject: onVictim(fillDisk), heal: healBroken(freeDisk)},
	{name: "full-disk-all", special: true, hold: 60 * time.Second, inject: onAll(fillDisk), heal: healBroken(freeDisk)},

	{name: "rotate-then-kill", special: true, inject: rotatingThen(killContainer), after: passwordChanged},
	{name: "rotate-then-delete", special: true, inject: rotatingThen(func(p pod) error {
		return run("kubectl", "delete", "pod", p.name, "--wait=false")
	}), after: passwordChanged},
	{name: "rotate-then-freeze-pod", special: true, hold: 50 * time.Second,
		inject: rotatingThen(signalAll("STOP", "")), heal: signalAll("CONT", ""), after: passwordChanged},
	{name: "rotate-then-cut-off", special: true, hold: 60 * time.Second,
		inject: rotatingThen(cut("peers", "api")), heal: mend, after: passwordChanged},
	{name: "rotate-then-lose-operator", special: true, inject: rotatingThen(loseOperatorThen(killContainer)), after: passwordChanged},
	{name: "freeze-pod-then-rotate", special: true, hold: 30 * time.Second,
		inject: thenRotate(signalAll("STOP", "")), heal: signalAll("CONT", ""), after: passwordChanged},
	{name: "cut-off-then-rotate", special: true, hold: 30 * time.Second,
		inject: thenRotate(cut("peers", "api")), heal: mendAPIFirst, after: passwordChanged},
	{name: "renew-then-kill", special: true, inject: renewingThen(killContainer), after: certificateChanged},
	{name: "renew-then-cut-off", special: true, hold: 60 * time.Second,
		inject: renewingThen(cut("peers", "api")), heal: mend, after: certificateChanged},
	{name: "new-ca-then-kill", special: true, inject: newCAThen(killContainer)},
	{name: "vault-down-then-kill", special: true, hold: 60 * time.Second, inject: withoutVault(killContainer), heal: startVault},
	{name: "vault-down-then-cut-off", special: true, hold: 60 * time.Second, inject: withoutVault(cut("peers", "api")),
		heal: func(p pod) error { return errors.Join(mend(p), startVault(p)) }},
	{name: "vault-password-then-kill", special: true, inject: vaultPasswordsThen(killContainer), after: passwordChanged},
	{name: "vault-password-then-cut-off", special: true, hold: 60 * time.Second,
		inject: vaultPasswordsThen(cut("peers", "api")), heal: mend, after: passwordChanged},
}

func faultNamed(name string) (fault, error) {
	for _, f := range faults {
		if f.name == name {
			return f, nil
		}
	}
	return fault{}, fmt.Errorf("unknown fault %q", name)
}

func controlPlane() string { return *kindName + "-control-plane" }

func stopAPI(pod) error  { return run("docker", "pause", controlPlane()) }
func startAPI(pod) error { return run("docker", "unpause", controlPlane()) }

// stallAPI lets the API hang again and again, for about as long as Patroni waits for an answer. Requests
// that a client has given up on are then carried out late, and collide with its next ones.
func stallAPI(pod) error {
	for range 12 {
		if err := signalAPI("STOP"); err != nil {
			return err
		}
		time.Sleep(8*time.Second + rand.N(2500*time.Millisecond))
		if err := signalAPI("CONT"); err != nil {
			return err
		}
		time.Sleep(time.Second + rand.N(5*time.Second))
	}
	return nil
}

// startAPIAndWatch goes on for a while, because Kubernetes can take the nodes for lost when it is
// back, and their pods out of the Services, until it has heard from them
func startAPIAndWatch(p pod) error {
	err := startAPI(p)
	time.Sleep(30 * time.Second)
	return err
}

func resumeAPIAndWatch(pod) error {
	err := signalAPI("CONT")
	time.Sleep(30 * time.Second)
	return err
}

func signalAPI(name string) error {
	return run("docker", "exec", controlPlane(), "pkill", "-"+name, "-x", "kube-apiserver")
}

// withoutAPI breaks something 45 seconds after the Kubernetes API went down, when the lease of the
// primary is long over. The API comes back 5 seconds later, so that a replica can take over at once.
func withoutAPI(next func(pod) error) func(pod) error {
	return func(p pod) error {
		if err := stopAPI(p); err != nil {
			return err
		}
		time.Sleep(45 * time.Second)
		err := next(p)
		time.Sleep(5 * time.Second)
		return errors.Join(err, startAPI(p))
	}
}

// onNode runs a shell script as root on the node of the pod
func onNode(p pod, script string) error {
	return run("docker", "exec", p.node, "bash", "-ec", script)
}

// inPod runs a shell script on the node, where the function pids lists the processes of the pod's
// main container and init is its first process
func inPod(p pod, script string) error { return inPodOr(p, "exit 1", script) }

// inPodOr runs the command gone instead if the main container is not running
func inPodOr(p pod, gone, script string) error { return onNode(p, inPodScript(p, gone, script)) }

func inPodScript(p pod, gone, script string) string {
	return fmt.Sprintf(`
		id=$(crictl ps -q --state Running --label io.kubernetes.pod.uid=%s --label io.kubernetes.container.name=%s)
		[ -n "$id" ] || { echo "the container of the pod is not running" >&2; %s; }
		init=$(crictl inspect -o go-template --template '{{.info.pid}}' $id)
		ns=$(readlink /proc/$init/ns/pid)
		pids() { for d in /proc/[0-9]*; do [ "$(readlink $d/ns/pid 2>/dev/null)" = "$ns" ] && echo ${d#/proc/}; done; }
		set +e # processes come and go while this looks at them
		%s
		true`, p.uid, p.container, gone, script)
}

// moveShardsThen moves two shards to the worker, while clients write to them, and breaks its primary
// right after that
func moveShardsThen(next func(pod) error) func(pod) error {
	return func(p pod) error {
		coordinator, err := output("kubectl", "get", "pods", "-o", "jsonpath={.items[0].metadata.name}",
			"-l", "bgcluster.bestgres.io/name="+*sharded+"-coordinator,role=master")
		if err != nil {
			return err
		}
		for range 2 {
			moved, err := output("kubectl", "exec", coordinator, "-c", *sharded+"-coordinator", "--", "psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-Atc",
				`SELECT s.shardid, citus_move_shard_placement(s.shardid, s.nodename, s.nodeport, n.nodename, n.nodeport, 'force_logical')
				FROM (SELECT s.* FROM citus_shards s JOIN pg_dist_node o USING (nodename, nodeport)
					WHERE table_name = 'failure_lists'::regclass AND o.groupid <> `+p.group+` AND o.noderole = 'primary' LIMIT 1) s, pg_dist_node n
				WHERE n.groupid = `+p.group+` AND n.noderole = 'primary'`)
			if err != nil {
				return err
			}
			if strings.TrimSpace(moved) == "" {
				return fmt.Errorf("there was no shard to move")
			}
		}
		return next(p)
	}
}

func killContainer(p pod) error { return inPod(p, `kill -9 $init || exit 1`) }

// signalAll sends a signal to the processes of the pod whose command line has the text
func signalAll(signal, text string) func(pod) error {
	return func(p pod) error {
		gone := "exit 1"
		if signal == "CONT" {
			gone = "exit 0" // the guard has stopped the container meanwhile, so nothing is frozen anymore
		}
		return inPodOr(p, gone, fmt.Sprintf(`
			for f in $(pids); do
				[ "$(cat /proc/$f/comm)" = postgres ] && [ -n %q ] && continue
				tr '\0' ' ' </proc/$f/cmdline | grep -q -- %q && kill -%s $f
			done 2>/dev/null`, text, text, signal))
	}
}

// cut drops all packets between the pod and its peers, the Kubernetes API or both. The rules are in
// the FORWARD chain of the pod's node, after the addresses of Services were replaced by real ones.
func cut(from ...string) func(pod) error {
	return func(p pod) error {
		var rules []string
		drop := func(address string) {
			for _, direction := range []string{"-s %[2]s -d %[3]s", "-s %[3]s -d %[2]s"} {
				rules = append(rules, fmt.Sprintf("iptables -A %[1]s "+direction+" -j DROP", chain(p), p.ip, address))
			}
		}
		for _, target := range from {
			if target == "peers" {
				for _, address := range p.peers {
					drop(address)
				}
				continue
			}
			address, err := output("docker", "inspect", "-f", "{{.NetworkSettings.Networks.kind.IPAddress}}", controlPlane())
			if err != nil {
				return err
			}
			drop(strings.TrimSpace(address))
		}
		return onNode(p, fmt.Sprintf("iptables -N %[1]s 2>/dev/null && iptables -I FORWARD 1 -j %[1]s\n%[2]s", chain(p), strings.Join(rules, "\n")))
	}
}

func mend(p pod) error {
	return onNode(p, fmt.Sprintf("iptables -D FORWARD -j %[1]s; iptables -F %[1]s; iptables -X %[1]s", chain(p)))
}

// mendAPIFirst lets the pod reach the Kubernetes API again, and its peers only later. So it reads new
// passwords before it can follow the new primary, while its own data has the previous ones.
func mendAPIFirst(p pod) error {
	if err := mend(p); err != nil {
		return err
	}
	if err := cut("peers")(p); err != nil {
		return err
	}
	time.Sleep(30 * time.Second)
	return mend(p)
}

func chain(p pod) string { return "CUT-" + p.uid[:8] }
