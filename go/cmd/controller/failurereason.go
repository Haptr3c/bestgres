package controller

import (
	"bytes"
	"regexp"
	"sync"
)

const terminationLog = "/dev/termination-log"

// failureLine matches what stops a restore: errors of pgBackRest and Postgres. Patroni only logs a
// stack trace that does not contain them.
var failureLine = regexp.MustCompile(`P\d\d\s+ERROR: (.+)|(?:FATAL|PANIC):\s+(.+)`)

// startupNoise is what clients are told while the database starts
var startupNoise = []byte("the database system is ")

// failureReason remembers the last error in the output of the main process. The operator reads it from the
// termination message, because it deletes the pod of a failed restore drill and with it the log.
type failureReason struct {
	mutex sync.Mutex
	line  []byte
	last  string
}

func (f *failureReason) Write(data []byte) (int, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for rest := data; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			f.add(rest)
			break
		}
		f.add(rest[:end])
		if match := failureLine.FindSubmatch(f.line); match != nil && !bytes.Contains(f.line, startupNoise) {
			f.last = string(append(match[1], match[2]...))
		}
		f.line, rest = f.line[:0], rest[end+1:]
	}
	return len(data), nil
}

// add keeps the start of a line. The rest of a very long one does not matter.
func (f *failureReason) add(part []byte) {
	const limit = 1024
	f.line = append(f.line, part[:min(len(part), limit-len(f.line))]...)
}

func (f *failureReason) String() string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.last
}
