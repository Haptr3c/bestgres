package controller

import (
	"bytes"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"

	bestgresv1 "bestgres/api/v1"
)

const terminationLog = "/dev/termination-log"

// failureLine matches what stops a restore: errors of pgBackRest and of Postgres, which logs in JSON when
// audit logging is on. Patroni only logs a stack trace that does not contain them.
var failureLine = regexp.MustCompile(`P\d\d\s+ERROR: (.+)|(?:FATAL|PANIC):\s+(.+)|"error_severity":"(?:FATAL|PANIC)",.*?"message":"((?:[^"\\]|\\.)*)`)

// startupNoise is what clients are told while the database starts
var startupNoise = []byte("the database system is ")

// failureReason remembers the last error in the output of the main process and of Postgres. The operator
// reads it from the termination message, because it deletes the pod of a failed restore drill and with it the
// log. It is nil in all other pods.
type failureReason struct {
	mutex sync.Mutex
	last  string
}

func newFailureReason(bgCluster *bestgresv1.BGCluster) *failureReason {
	if bgCluster.Labels[bestgresv1.RestoreDrillLabel] == "" {
		return nil
	}
	return &failureReason{}
}

// watch returns a writer that passes everything on to output and looks for errors in it
func (f *failureReason) watch(output io.Writer) io.Writer {
	if f == nil {
		return output
	}
	return io.MultiWriter(output, &failureWatcher{reason: f})
}

func (f *failureReason) String() string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.last
}

// report leaves the reason for the operator
func (f *failureReason) report(path string) {
	if f == nil || f.String() == "" {
		return
	}
	if err := os.WriteFile(path, []byte(f.String()), 0o644); err != nil {
		log.Printf("Failed to report why the restore failed: %v", err)
	}
}

// failureWatcher puts the lines of one output together
type failureWatcher struct {
	reason *failureReason
	line   []byte
}

func (w *failureWatcher) Write(data []byte) (int, error) {
	for rest := data; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			w.add(rest)
			break
		}
		w.add(rest[:end])
		if match := failureLine.FindSubmatch(w.line); match != nil && !bytes.Contains(w.line, startupNoise) {
			text := string(bytes.Join(match[1:], nil))
			w.reason.mutex.Lock()
			w.reason.last = strings.ReplaceAll(text, `\"`, `"`)
			w.reason.mutex.Unlock()
		}
		w.line, rest = w.line[:0], rest[end+1:]
	}
	return len(data), nil
}

// add keeps the start of a line. The rest of a very long one does not matter.
func (w *failureWatcher) add(part []byte) {
	const limit = 1024
	w.line = append(w.line, part[:min(len(part), limit-len(w.line))]...)
}
