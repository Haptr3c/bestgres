package audit

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Log passes the log of PostgreSQL on, from named pipes that take the place of its log files. Nothing is
// written to a disk that could fill up.
type Log struct {
	pipes   []*os.File
	reading sync.WaitGroup
}

// OpenLog creates the pipes in a directory and copies what PostgreSQL writes to them to output. It has
// to be called before PostgreSQL starts, which would create ordinary files otherwise.
func OpenLog(directory string, output io.Writer) (*Log, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	l := &Log{}
	lines := &lineWriter{output: output}
	for _, pipe := range []struct {
		name    string
		convert func(line []byte) []byte
	}{{logName, nil}, {logName + ".json", convertEntry}} {
		path := filepath.Join(directory, pipe.name)
		// Left over when the container restarted
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			return nil, fmt.Errorf("creating the pipe %s: %w", path, err)
		}
		// Also open for writing, so that it does not end when PostgreSQL restarts. Without
		// O_NONBLOCK, Close could not interrupt a read.
		file, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		l.pipes = append(l.pipes, file)
		l.reading.Go(func() { copyLines(file, lines, pipe.convert) })
	}
	return l, nil
}

// Close passes on what is still in the pipes. Call it when PostgreSQL has ended.
func (l *Log) Close() {
	for _, pipe := range l.pipes {
		if err := pipe.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
			log.Printf("Failed to finish reading the log of PostgreSQL: %v", err)
			return
		}
	}
	l.reading.Wait()
}

// lineWriter keeps the lines of both pipes apart
type lineWriter struct {
	sync.Mutex
	output io.Writer
}

func (w *lineWriter) write(line []byte) {
	w.Lock()
	defer w.Unlock()
	// There is nowhere else to report a problem with the standard output
	_, _ = w.output.Write(line)
}

func copyLines(input io.Reader, output *lineWriter, convert func(line []byte) []byte) {
	reader := bufio.NewReader(input)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte("\n"))
			if convert != nil {
				line = convert(line)
			}
			output.write(append(line, '\n'))
		}
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				log.Printf("Failed to read the log of PostgreSQL: %v", err)
			}
			return
		}
	}
}

// Entry is what pgAudit adds to an entry of the log
type Entry struct {
	// Type is SESSION if the class was selected, or OBJECT if the audit role has access to the table
	Type           string `json:"type"`
	StatementID    string `json:"statement_id"`
	SubstatementID string `json:"substatement_id"`
	Class          string `json:"class"`
	Command        string `json:"command"`
	ObjectType     string `json:"object_type,omitempty"`
	ObjectName     string `json:"object_name,omitempty"`
	Statement      string `json:"statement,omitempty"`
	Parameters     string `json:"parameters,omitempty"`
	Rows           string `json:"rows,omitempty"`
}

const auditPrefix = "AUDIT: "

// passwordHash finds what PostgreSQL stores for a password. Whoever has it can try out passwords. pgAudit
// only leaves out passwords in statements that create or change a role, but Citus sends the workers a
// SELECT with such a statement in it.
var passwordHash = regexp.MustCompile(`SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+|\bmd5[0-9a-f]{32}\b`)

// convertEntry replaces the comma-separated message of an audit entry with an object. All other entries
// stay as they are, and so does one that it does not understand, so that none is lost. Password hashes are
// removed from all of them.
func convertEntry(line []byte) []byte {
	line = passwordHash.ReplaceAll(line, []byte("<REDACTED>"))
	if !bytes.Contains(line, []byte(auditPrefix)) {
		return line
	}
	entry := map[string]json.RawMessage{}
	message := ""
	if json.Unmarshal(line, &entry) != nil || json.Unmarshal(entry["message"], &message) != nil {
		return line
	}
	values, found := strings.CutPrefix(message, auditPrefix)
	if !found {
		return line
	}
	parsed, err := parseEntry(values)
	if err != nil {
		return line
	}
	audit, err := encode(parsed)
	if err != nil {
		return line
	}
	delete(entry, "message")
	entry["audit"] = audit
	converted, err := encode(entry)
	if err != nil {
		return line
	}
	return converted
}

func parseEntry(values string) (*Entry, error) {
	reader := csv.NewReader(strings.NewReader(values))
	reader.FieldsPerRecord = -1
	fields, err := reader.Read()
	if err != nil {
		return nil, err
	}
	if _, err := reader.Read(); err != io.EOF || len(fields) < 9 || len(fields) > 10 {
		return nil, fmt.Errorf("not an entry of pgAudit")
	}
	entry := &Entry{Type: fields[0], StatementID: fields[1], SubstatementID: fields[2], Class: fields[3], Command: fields[4],
		ObjectType: fields[5], ObjectName: fields[6], Statement: fields[7], Parameters: fields[8]}
	if len(fields) == 10 {
		entry.Rows = fields[9]
	}
	return entry, nil
}

// encode does not escape <, > and &, which are common in SQL
func encode(value any) ([]byte, error) {
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
