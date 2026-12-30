package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// sample writes down what every process of the cluster and of the operator uses, to find leaks in long runs
func sample() error {
	if *outDir == "" {
		return nil
	}
	pods, err := instances()
	if err != nil {
		return err
	}
	out, err := output("kubectl", "get", "pods", "-l", "app.kubernetes.io/name=bestgres-operator", "-o",
		"jsonpath={.items[0].metadata.uid} {.items[0].spec.nodeName} {.items[0].spec.containers[0].name}")
	if err != nil {
		return err
	}
	if f := strings.Fields(out); len(f) == 3 {
		pods = append(pods, pod{name: "operator", uid: f[0], node: f[1], container: f[2]})
	}
	file, err := os.OpenFile(filepath.Join(*outDir, "samples.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	for i, p := range pods {
		record := map[string]any{"time": time.Now().Unix(), "cluster": *cluster, "pod": p.name, "primary": i == 0}
		// The start of the first process tells whether the container was restarted in between
		text, err := onNodeOutput(p, inPodScript(p, "exit 0", `
			echo "start $(awk '{print $22}' /proc/$init/stat)"
			echo "memory $(for f in $(pids); do cat /proc/$f/smaps_rollup; done 2>/dev/null | awk '/^Pss:/{s += $2} END {print s}')"
			for f in $(pids); do
				n=$(cat /proc/$f/comm 2>/dev/null) || continue
				case $n in postgres|sh|bash) continue;; esac
				echo "rss:$n $(awk '/^VmRSS/{print $2}' /proc/$f/status)"
				echo "files:$n $(ls /proc/$f/fd | wc -l)"
			done 2>/dev/null
			echo "processes $(pids | wc -l)"
			wal=$(ls -d /proc/$init/root/home/postgres/pgdata/pgroot/data/pg_wal 2>/dev/null) && echo "wal $(du -sk $wal/ | cut -f1)"
			true`))
		if err != nil {
			return err
		}
		for line := range strings.Lines(text) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			if number, err := strconv.ParseInt(value, 10, 64); err == nil {
				old, _ := record[name].(int64)
				record[name] = old + number
			}
		}
		if i < len(pods)-1 || p.name != "operator" {
			answer, err := output("kubectl", "exec", p.name, "-c", p.container, "--", "psql", "-U", "postgres", "-AtF ", "-c",
				`SELECT (SELECT count(*) FROM pg_stat_activity), (SELECT count(*) FROM pg_replication_slots),
				(SELECT count(*) FROM pg_prepared_xacts), pg_database_size('postgres')/1024`)
			if f := strings.Fields(answer); err == nil && len(f) == 4 {
				record["sessions"], record["slots"], record["prepared"], record["database"] = f[0], f[1], f[2], f[3]
			}
		}
		if err := encoder.Encode(record); err != nil {
			return err
		}
	}
	return nil
}

func onNodeOutput(p pod, script string) (string, error) {
	return output("docker", "exec", p.node, "bash", "-ec", script)
}

func (r *Result) logins() string {
	if r.Refused+r.Untrusted == 0 {
		return ""
	}
	return fmt.Sprintf(" | logins refused %d, certificates not trusted %d", r.Refused, r.Untrusted)
}
