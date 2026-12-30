package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// These faults need the disks of volumes.sh, one file system for each volume.

// disks returns where the volumes of a pod are mounted on its node
func disks(p pod) ([]string, error) {
	var paths []string
	for _, volume := range []string{"pgdata", "controller"} {
		name, err := output("kubectl", "get", "pvc", volume+"-"+p.name, "-o", "jsonpath={.spec.volumeName}")
		if err != nil {
			return nil, err
		}
		path, err := output("kubectl", "get", "pv", name, "-o", "jsonpath={.spec.local.path}")
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(path, "/mnt/disks/") {
			return nil, fmt.Errorf("the volume of %s is not a disk of volumes.sh", p.name)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// broken remembers which pods a fault hit, because their roles change until the repair
var broken []pod

// onEach does something to several pods at the same moment
func onEach(pods []pod, do func(pod) error) error {
	errs := make([]error, len(pods))
	var wait sync.WaitGroup
	for i, p := range pods {
		wait.Go(func() { errs[i] = do(p) })
	}
	wait.Wait()
	return errors.Join(errs...)
}

// onVictim and onAll choose the pods for a fault, and healBroken repairs the same ones
func onVictim(do func(pod) error) func(pod) error {
	return func(p pod) error {
		broken = []pod{p}
		return do(p)
	}
}

func onAll(do func(pod) error) func(pod) error {
	return func(pod) error {
		pods, err := instances()
		if err != nil {
			return err
		}
		broken = pods
		return onEach(pods, do)
	}
}

// onEverything also hits the other members of a sharded cluster, as when the whole room loses power
func onEverything(do func(pod) error) func(pod) error {
	return func(pod) error {
		out, err := output("kubectl", "get", "pods", "-l", "cluster-name="+*sharded+"-citus", "-o",
			`jsonpath={range .items[*]}{.metadata.name} {.metadata.uid} {.spec.nodeName} {.metadata.labels.bgcluster\.bestgres\.io/name}{"\n"}{end}`)
		if err != nil {
			return err
		}
		broken = nil
		for line := range strings.Lines(out) {
			if f := strings.Fields(line); len(f) == 4 {
				broken = append(broken, pod{name: f[0], uid: f[1], node: f[2], container: f[3]})
			}
		}
		if len(broken) < 2 {
			return fmt.Errorf("no sharded cluster found")
		}
		return onEach(broken, do)
	}
}

func healBroken(do func(pod) error) func(pod) error {
	return func(pod) error { return onEach(broken, do) }
}

// losePower stops the file systems of a pod without writing back what is only in memory, and then kills
// the pod. This is how the kernel's own tests (xfstests) simulate a power cut: what was not synced is gone,
// and the journal is replayed at the next mount.
func losePower(p pod) error {
	paths, err := disks(p)
	if err != nil {
		return err
	}
	// The image of the node has no tool for this, so this program does it there too
	if err := copyToNode(p.node); err != nil {
		return err
	}
	return inPod(p, "failure shutdown "+strings.Join(paths, " ")+" || exit 1; kill -9 $init")
}

var (
	copying sync.Mutex
	copied  = map[string]bool{}
)

// copyToNode does it once, because a program that runs for another pod of the node cannot be replaced
func copyToNode(node string) error {
	copying.Lock()
	defer copying.Unlock()
	if copied[node] {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := run("docker", "cp", self, node+":/usr/local/bin/failure"); err != nil {
		return err
	}
	copied[node] = true
	return nil
}

// shutdown stops ext4 file systems at once, without flushing their journal
func shutdown(paths []string) error {
	const request, noLogFlush = 0x8004587d, 2 // EXT4_IOC_SHUTDOWN
	flags := uint32(noLogFlush)
	var opened []*os.File
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		opened = append(opened, f)
	}
	for _, f := range opened {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, uintptr(unsafe.Pointer(&flags))); errno != 0 {
			return fmt.Errorf("%s: %w", f.Name(), errno)
		}
	}
	return nil
}

// powerOn mounts the file systems again, which replays their journals, and lets new pods use them
func powerOn(pod) error {
	// A new pod must not find the old mounts, so none starts on these nodes for now
	for _, p := range broken {
		if err := run("kubectl", "cordon", p.node); err != nil {
			return err
		}
		defer run("kubectl", "uncordon", p.node)
	}
	return onEach(broken, remount)
}

func remount(p pod) error {
	paths, err := disks(p)
	if err != nil {
		return err
	}
	if err := run("kubectl", "delete", "pod", p.name, "--grace-period=0", "--force"); err != nil {
		return err
	}
	for _, path := range paths {
		image := "/var/disks/" + strings.TrimPrefix(path, "/mnt/disks/")
		if err := eventually(2*time.Minute, "the end of the old mounts of "+p.name, func() error {
			return onNode(p, fmt.Sprintf(`
				device=$(findmnt -no MAJ:MIN %[1]s | tr -d ' ')
				if [ -n "$device" ]; then
					[ "$(awk -v d="$device" '$3 == d' /proc/self/mountinfo | wc -l)" = 1 ] || { echo "still in use" >&2; exit 1; }
					umount %[1]s
				fi
				[ -z "$(losetup -j %[2]s)" ] || { echo "the device is still in use" >&2; exit 1; }`, path, image))
		}); err != nil {
			return err
		}
		if err := onNode(p, fmt.Sprintf("mount -o loop %s %s", image, path)); err != nil {
			return err
		}
	}
	return nil
}

// fillDisk leaves no byte free on the data volume
func fillDisk(p pod) error {
	paths, err := disks(p)
	if err != nil {
		return err
	}
	return onNode(p, fmt.Sprintf(`
		cd %s
		case $(findmnt -no SOURCE -T .) in /dev/loop*) ;; *) echo "not a disk of its own" >&2; exit 1;; esac
		for i in 1 2 3; do
			fallocate -l $(($(stat -f -c '%%a * %%S' .))) filler-$i 2>/dev/null || true
			dd if=/dev/zero of=filler-$i-rest bs=4k 2>/dev/null || true
			sleep 1
		done
		[ $(stat -f -c %%a .) -lt 100 ] || { echo "the disk is not full" >&2; exit 1; }`, paths[0]))
}

func freeDisk(p pod) error {
	paths, err := disks(p)
	if err != nil {
		return err
	}
	return onNode(p, "rm -f "+paths[0]+"/filler-*")
}

// fillWithLog fills the disk and then makes Postgres need more room for its write-ahead log. Otherwise it
// goes on in the files that it has, and only tables cannot grow.
func fillWithLog(p pod) error {
	if err := fillDisk(p); err != nil {
		return err
	}
	for range 200 {
		// Fails as soon as Postgres stops, which is the point
		if err := run("kubectl", "exec", p.name, "-c", p.container, "--", "psql", "-U", "postgres", "-qc",
			"SELECT pg_logical_emit_message(false, 'failure', 'x'), pg_switch_wal()"); err != nil {
			return nil
		}
	}
	return fmt.Errorf("Postgres does not mind the full disk")
}
