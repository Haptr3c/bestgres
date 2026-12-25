package controller

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// TestSuperviseCollectsOrphans runs supervise in a separate process that adopts orphans, as PID 1 does.
func TestSuperviseCollectsOrphans(t *testing.T) {
	if os.Getenv("SUPERVISE_HELPER") == "1" {
		const prSetChildSubreaper = 36
		if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
			os.Exit(99)
		}
		// The inner shell leaves an orphan behind. /proc still lists it if nobody collects it.
		script := `orphan=$(sh -c 'sleep 0.2 >/dev/null 2>&1 & echo $!'); sleep 1; [ -e "/proc/$orphan" ] && exit 1; exit 7`
		code, err := supervise("/bin/sh", []string{"sh", "-c", script})
		if err != nil {
			os.Exit(98)
		}
		os.Exit(code)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSuperviseCollectsOrphans$")
	cmd.Env = append(os.Environ(), "SUPERVISE_HELPER=1")
	output, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 7 {
		t.Errorf("exit code %d, want 7 (1 means the orphan was not collected)\n%s", code, output)
	}
}
