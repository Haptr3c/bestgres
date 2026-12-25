package controller

import (
	"log"
	"os"
	"os/signal"
	"syscall"
)

// superviseSelf runs this binary again as a child process and does not return.
// The kernel hands orphaned processes to PID 1, which has to collect them when they end. Postgres is
// one of them, and Patroni waits forever for a Postgres that ended but was never collected. The
// controller cannot do this itself, because it would take exit statuses away from its own commands.
func superviseSelf() {
	executable, err := os.Executable()
	if err != nil {
		log.Printf("Error finding own executable: %v", err)
		os.Exit(1)
	}
	code, err := supervise(executable, os.Args)
	if err != nil {
		log.Printf("Error starting controller: %v", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// supervise runs a program, passes termination signals on to it and collects every child process
// until the program ends. It returns the program's exit code.
func supervise(path string, args []string) (int, error) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(signals)

	pid, err := syscall.ForkExec(path, args, &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{os.Stdin.Fd(), os.Stdout.Fd(), os.Stderr.Fd()},
	})
	if err != nil {
		return 0, err
	}

	go func() {
		for s := range signals {
			_ = syscall.Kill(pid, s.(syscall.Signal))
		}
	}()

	for {
		var status syscall.WaitStatus
		ended, err := syscall.Wait4(-1, &status, 0, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if ended != pid {
			continue
		}
		if status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return status.ExitStatus(), nil
	}
}
