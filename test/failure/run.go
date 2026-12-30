package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// pod is an instance of the cluster under test
type pod struct {
	name, uid, ip, node, container string
	group                          string   // Citus group, if it is part of a sharded cluster
	peers                          []string // addresses of the other instances
}

func say(format string, args ...any) {
	fmt.Printf("%s %s: %s\n", time.Now().Format("15:04:05"), *cluster, fmt.Sprintf(format, args...))
}

func output(name string, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func run(name string, args ...string) error {
	_, err := output(name, args...)
	return err
}

func apply(manifest string) error {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl apply: %w: %s", err, out)
	}
	return nil
}

func eventually(limit time.Duration, what string, check func() error) error {
	var err error
	for start := time.Now(); time.Since(start) < limit; time.Sleep(time.Second) {
		if err = check(); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%s did not happen within %v: %w", what, limit, err)
}

func userSecret() string {
	name := *cluster
	if *sharded != "" {
		name = *sharded
	}
	return name + "-user-" + strings.ReplaceAll(*user, "_", "-")
}

func clientPod() string { return *cluster + "-failure-client" }

func inClient(args ...string) (string, error) {
	return output("kubectl", append([]string{"exec", clientPod(), "--", "/failure", "-sharded=" + *sharded}, args...)...)
}

// instances returns the pods of the cluster, the primary first
func instances() ([]pod, error) {
	out, err := output("kubectl", "get", "pods", "-l", "bgcluster.bestgres.io/name="+*cluster, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name, UID string
				Labels    map[string]string
			}
			Spec   struct{ NodeName string }
			Status struct{ PodIP string }
		}
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	var primaries, replicas []pod
	for _, item := range list.Items {
		p := pod{name: item.Metadata.Name, uid: item.Metadata.UID, ip: item.Status.PodIP, node: item.Spec.NodeName, container: *cluster, group: item.Metadata.Labels["citus-group"]}
		if *container != "" {
			p.container = *container
		}
		for _, other := range list.Items {
			if other.Metadata.Name != p.name {
				p.peers = append(p.peers, other.Status.PodIP)
			}
		}
		if item.Metadata.Labels["role"] == "master" {
			primaries = append(primaries, p)
		} else {
			replicas = append(replicas, p)
		}
	}
	if len(primaries) != 1 {
		return nil, fmt.Errorf("%d pods are labelled as the primary", len(primaries))
	}
	return append(primaries, replicas...), nil
}

// healthy asks Patroni about the instances. It fails unless all of them are in order.
func healthy() error {
	pods, err := instances()
	if err != nil {
		return err
	}
	out, err := output("kubectl", "exec", pods[0].name, "-c", pods[0].container, "--",
		"/opt/patroni/bin/patronictl", "-c", "/run/postgresql/patroni.yaml", "list", "-f", "json")
	if err != nil {
		return err
	}
	type member struct {
		Member, Role, State string
		TL                  int
		Group               *int // Patroni lists all groups of a sharded cluster
	}
	var all, members []member
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return err
	}
	for _, m := range all {
		if m.Group == nil || strconv.Itoa(*m.Group) == pods[0].group {
			members = append(members, m)
		}
	}
	if len(members) != len(pods) {
		return fmt.Errorf("Patroni knows %d of %d instances", len(members), len(pods))
	}
	timeline := 0
	for _, m := range members {
		timeline = max(timeline, m.TL)
	}
	for _, m := range members {
		leader := m.Role == "Leader"
		if leader != (m.Member == pods[0].name) || (leader && m.State != "running") || (!leader && (m.State != "streaming" || m.TL != timeline)) {
			return fmt.Errorf("%s is %s, %s, on timeline %d", m.Member, m.Role, m.State, m.TL)
		}
	}
	return replicated(pods)
}

// replicated waits until every replica can take over without losing a write. A new one cannot yet, see
// docs/replication.md.
func replicated(pods []pod) error {
	mode, err := output("kubectl", "get", "bgcluster", *cluster, "-o", "jsonpath={.spec.replicationMode}")
	if err != nil || mode == "asynchronous" {
		return err
	}
	name := *cluster + "-sync"
	if *sharded != "" {
		name = *sharded + "-citus-" + pods[0].group + "-sync"
	}
	standbys, err := output("kubectl", "get", "configmap", name, "-o", "jsonpath={.metadata.annotations.sync_standby}")
	if err != nil {
		return err
	}
	names := strings.Split(standbys, ",")
	for _, p := range pods[1:] {
		if !slices.Contains(names, p.name) {
			return fmt.Errorf("%s cannot take over yet, only %q can", p.name, standbys)
		}
	}
	return nil
}

// prepare starts the client pod, and a Service for every instance that ignores its role and
// readiness. It returns the addresses of all Services, the main one first. Clients that use it stay with an old primary for as long as it answers.
func prepare() ([]string, error) {
	pods, err := instances()
	if err != nil {
		return nil, err
	}
	services, secret, ca := []string{*cluster}, credentialsSecret(), *cluster+"-ca"
	if *sharded != "" {
		// Everything goes through the coordinator
		services, ca = []string{*sharded + "-coordinator"}, *sharded+"-coordinator-ca"
		pods = nil
	}
	for _, p := range pods {
		services = append(services, p.name)
		if err := apply(fmt.Sprintf(`
apiVersion: v1
kind: Service
metadata: {name: %[1]s, labels: {failure-test: %[2]s}}
spec:
  publishNotReadyAddresses: true
  selector: {statefulset.kubernetes.io/pod-name: %[1]s}
  ports: [{port: 5432}]
`, p.name, *cluster)); err != nil {
			return nil, err
		}
	}
	if *user != "" {
		secret = userSecret()
	}
	if *pooler {
		services = append(services, services[0]+"-pooler")
	}
	if err := run("kubectl", "delete", "pod", clientPod(), "--ignore-not-found", "--grace-period=1"); err != nil {
		return nil, err
	}
	err = apply(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, labels: {failure-test: %s}}
spec:
  restartPolicy: Never
  containers:
  - name: client
    image: %s
    imagePullPolicy: IfNotPresent
    args: [sleep]
    volumeMounts: [{name: data, mountPath: /data}, {name: login, mountPath: /login}, {name: ca, mountPath: /ca}]
  securityContext: {fsGroup: 65532}
  volumes:
  - {name: data, emptyDir: {}}
  - {name: login, secret: {secretName: %s}}
  - {name: ca, configMap: {name: %s, optional: true}}
`, clientPod(), *cluster, *image, secret, ca))
	if err != nil {
		return nil, err
	}
	// By address, because the DNS server may go down together with the API server
	var targets []string
	for _, name := range services {
		address, err := output("kubectl", "get", "service", name, "-o", "jsonpath={.spec.clusterIP}")
		if err != nil {
			return nil, err
		}
		targets = append(targets, address)
	}
	return targets, run("kubectl", "wait", "--for=condition=Ready", "pod/"+clientPod(), "--timeout=120s")
}

func test() error {
	if *cluster == "" {
		return fmt.Errorf("-cluster is needed")
	}
	var chosen []fault
	if *only == "" {
		for _, f := range faults {
			if !f.shared && !f.special && (!f.moves || (*sharded != "" && strings.HasPrefix(*cluster, *sharded+"-worker-"))) {
				chosen = append(chosen, f)
			}
		}
	} else {
		for _, name := range strings.Split(*only, ",") {
			f, err := faultNamed(name)
			if err != nil {
				return err
			}
			chosen = append(chosen, f)
		}
	}
	for _, f := range chosen {
		if f.moves && (*sharded == "" || !strings.HasPrefix(*cluster, *sharded+"-worker-")) {
			return fmt.Errorf("%s needs -sharded, and one of its workers as -cluster", f.name)
		}
	}
	if err := eventually(*recovery, "a healthy cluster", healthy); err != nil {
		return err
	}
	targets, err := prepare()
	if err != nil {
		return err
	}
	runs, unsafe := 0, 0
	start, lastCA := time.Now(), time.Now()
	for round := 1; round <= *rounds || time.Since(start) < *duration; round++ {
		next := chosen
		if *duration > 0 {
			next = []fault{chosen[rand.IntN(len(chosen))]}
			if *newCA > 0 && time.Since(lastCA) > *newCA {
				f, err := faultNamed("new-ca-then-kill")
				if err != nil {
					return err
				}
				next, lastCA = []fault{f}, time.Now()
			}
		}
		for _, f := range next {
			runs++
			result, err := attempt(f, targets)
			if err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
			if err := report(f, round, result); err != nil {
				return err
			}
			if !result.Safe() || (*user != "" && result.Refused+result.Untrusted > 0) {
				unsafe++
			}
			if err := sample(); err != nil {
				say("no sample: %v", err)
			}
			if *maxOutage > 0 && result.Outage > *maxOutage {
				return fmt.Errorf("%s: no write was confirmed for %v", f.name, result.Outage)
			}
		}
	}
	if unsafe > 0 && *expect == "safe" {
		return fmt.Errorf("%d of %d runs broke a guarantee", unsafe, runs)
	}
	return nil
}

// attempt records one history: a few quiet seconds, the fault, the repair and the recovery
func attempt(f fault, targets []string) (*Result, error) {
	if _, err := inClient("setup", targets[0]); err != nil {
		return nil, err
	}
	pods, err := instances()
	if err != nil {
		return nil, err
	}
	victim := pods[0]
	if f.replica {
		if len(pods) < 2 {
			return nil, fmt.Errorf("there is no replica")
		}
		victim = pods[1]
	}
	if _, err := inClient("clear"); err != nil {
		return nil, err
	}
	workload := exec.Command("kubectl", "exec", clientPod(), "--", "/failure", "-sharded="+*sharded,
		fmt.Sprintf("-workers=%d", *workers), "-pause="+pause.String(), "load", strings.Join(targets, ","))
	if err := workload.Start(); err != nil {
		return nil, err
	}
	// Its stream may break together with the API server. The clients write the history to a file.
	go func() { _ = workload.Wait() }()
	defer inClient("stop") // also after a failure
	time.Sleep(4 * time.Second)
	say("%s on %s", f.name, victim.name)
	if err := f.inject(victim); err != nil {
		return nil, err
	}
	time.Sleep(f.hold)
	if f.heal != nil {
		// Without it the cluster stays broken, so a failure here is not a finding
		if err := f.heal(victim); err != nil {
			return nil, fmt.Errorf("the repair failed: %w", err)
		}
	}
	time.Sleep(3 * time.Second)
	if err := eventually(*recovery, "recovery", healthy); err != nil {
		return nil, err
	}
	if err := eventually(*recovery, "a write through the main Service", func() error {
		_, err := inClient("ping", targets[0])
		return err
	}); err != nil {
		return nil, err
	}
	if f.after != nil {
		if err := eventually(*recovery, "the end of the change", func() error { return f.after(victim) }); err != nil {
			return nil, err
		}
	}
	if err := eventually(*recovery, "a cluster that is ready", settled); err != nil {
		return nil, err
	}
	time.Sleep(3 * time.Second)
	if _, err := inClient("stop"); err != nil {
		return nil, err
	}
	history, err := inClient("history")
	if err != nil {
		return nil, err
	}
	if err := eventually(*recovery, "recovery", healthy); err != nil {
		return nil, err
	}
	var final string
	if err := eventually(*recovery, "the end of all transactions", func() (err error) {
		final, err = inClient("dump-primary", targets[0])
		return err
	}); err != nil {
		return nil, err
	}
	ops, err := decode[Op](history)
	if err != nil {
		return nil, err
	}
	lists, err := decode[list](final)
	if err != nil {
		return nil, err
	}
	if *outDir != "" {
		base := filepath.Join(*outDir, fmt.Sprintf("%s-%s-%d", *cluster, f.name, time.Now().Unix()))
		if err := os.WriteFile(base+".history.jsonl", []byte(history), 0o644); err != nil {
			return nil, err
		}
		if err := os.WriteFile(base+".final.jsonl", []byte(final), 0o644); err != nil {
			return nil, err
		}
	}
	byKey := map[int64][]int64{}
	for _, l := range lists {
		byKey[l.Key] = l.Values
	}
	var single []string // the Services of prepare that lead to one instance
	if *sharded == "" {
		single = targets[1 : 1+len(pods)]
	}
	result := check(ops, byKey, targets[0], single...)
	if result.Acknowledged < 100 {
		return nil, fmt.Errorf("only %d confirmed writes, which proves nothing", result.Acknowledged)
	}
	return result, sameEverywhere(final, targets[1:])
}

// sameEverywhere compares every instance with the primary
func sameEverywhere(final string, targets []string) error {
	for _, target := range targets {
		if err := eventually(time.Minute, target+" having the data of the primary", func() error {
			copied, err := inClient("dump", target)
			if err == nil && copied != final {
				err = fmt.Errorf("the lists differ")
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func report(f fault, round int, r *Result) error {
	say("%-26s confirmed %d, LOST %d, lost with warning %d, unknown %d, torn %d, resurrected %d, duplicated %d | two primaries: %d writes over %v, %d reads | stale reads %d, vanished %d | outage %v, timelines %d%s",
		f.name, r.Acknowledged, r.Lost, r.LostWithWarning, r.Unknown, r.Torn, r.Resurrected, r.Duplicated, r.SplitBrainWrites,
		r.SplitBrain.Round(time.Millisecond), r.SplitBrainReads, r.StaleReads, r.Vanished, r.Outage.Round(time.Millisecond), r.Timelines, r.logins())
	if *outDir == "" {
		return nil
	}
	file, err := os.OpenFile(filepath.Join(*outDir, "results.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(map[string]any{"cluster": *cluster, "fault": f.name, "round": round, "safe": r.Safe(), "result": r})
}

func decode[T any](text string) ([]T, error) {
	var all []T
	decoder := json.NewDecoder(strings.NewReader(text))
	for {
		var one T
		if err := decoder.Decode(&one); err == io.EOF {
			return all, nil
		} else if err != nil {
			return nil, err
		}
		all = append(all, one)
	}
}

func describe(op Op) string {
	text, _ := json.Marshal(op)
	return string(text)
}

func printHistory() error {
	if err := eventually(time.Minute, "the end of the load", func() error {
		_, err := os.Stat(doneFile)
		return err
	}); err != nil {
		return err
	}
	file, err := os.Open(historyFile)
	if err != nil {
		return err
	}
	defer file.Close()
	out := bufio.NewWriter(os.Stdout)
	if _, err := io.Copy(out, file); err != nil {
		return err
	}
	return out.Flush()
}
