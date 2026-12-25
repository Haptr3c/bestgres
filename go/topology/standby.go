package topology

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A sharded standby may only be promoted at a restore point, because only there do the shards match.
// So its members replay up to one restore point, wait until the next one is in the backup repository
// of every member of the source, and then replay up to that:
//
//  1. The source's coordinator puts a description of each restore point next to its WAL.
//  2. The standby's coordinator pod finds it and passes it on with StandbyPointAnnotation.
//  3. The operator hands every member its part with StandbyTargetAnnotation.
//  4. The restore_command of the members holds back all WAL after the restore point.
const (
	// StandbyPointAnnotation holds the JSON encoded StandbyPoint on the pods of a standby's coordinator
	StandbyPointAnnotation = "bgshardedcluster.bestgres.io/standby-point"
	// StandbyTargetAnnotation holds the JSON encoded StandbyTarget on a member BGCluster of a standby
	StandbyTargetAnnotation = "bgshardedcluster.bestgres.io/standby-target"
)

// StandbyPoint is a restore point that has reached the backup repositories of all members
type StandbyPoint struct {
	Name string `json:"name"`
	// Time of the restore point. Everything committed before it is included.
	Time        time.Time `json:"time"`
	SegmentSize int64     `json:"segmentSize"`
	// Members by Citus group
	Members []StandbyPosition `json:"members"`
}

// StandbyPosition tells where to find a restore point in the WAL of one member
type StandbyPosition struct {
	// Path of the member's backup repository in the bucket
	Path string `json:"path"`
	// Timeline as the first eight digits of the names of its WAL files
	Timeline string `json:"timeline"`
	// From is a WAL position before the restore point, and To one after it
	From LSN `json:"from"`
	To   LSN `json:"to"`
}

// StandbyTarget is how far one member of a standby may replay
type StandbyTarget struct {
	Name        string    `json:"name"`
	Time        time.Time `json:"time"`
	SegmentSize int64     `json:"segmentSize"`
	// Members is the number of members the source had, with its coordinator
	Members int `json:"members"`
	StandbyPosition
}

// Target returns the part of the restore point for one Citus group
func (p *StandbyPoint) Target(group int) StandbyTarget {
	return StandbyTarget{
		Name: p.Name, Time: p.Time, SegmentSize: p.SegmentSize, Members: len(p.Members), StandbyPosition: p.Members[group],
	}
}

// LSN is a position in the WAL. It is written like PostgreSQL does, such as 0/3000060.
type LSN uint64

// ParseLSN reads PostgreSQL's notation
func ParseLSN(text string) (LSN, error) {
	high, low, found := strings.Cut(strings.TrimSpace(text), "/")
	h, err := strconv.ParseUint(high, 16, 32)
	if err == nil && found {
		var l uint64
		if l, err = strconv.ParseUint(low, 16, 32); err == nil {
			return LSN(h<<32 | l), nil
		}
	}
	return 0, fmt.Errorf("invalid WAL position %q", text)
}

func (l LSN) String() string { return fmt.Sprintf("%X/%X", uint64(l)>>32, uint32(l)) }

// MarshalText implements encoding.TextMarshaler
func (l LSN) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler
func (l *LSN) UnmarshalText(text []byte) (err error) {
	*l, err = ParseLSN(string(text))
	return err
}

// SegmentName returns the name of a WAL file from its position, counted in files
func SegmentName(timeline string, number, segmentSize int64) string {
	perID := (int64(1) << 32) / segmentSize
	return fmt.Sprintf("%s%08X%08X", timeline, number/perID, number%perID)
}

// SegmentNumber is the reverse of SegmentName
func SegmentNumber(name string, segmentSize int64) (int64, error) {
	if len(name) != 24 || segmentSize <= 0 {
		return 0, fmt.Errorf("unexpected WAL file %q of %d bytes", name, segmentSize)
	}
	high, err := strconv.ParseInt(name[8:16], 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected WAL file %q: %w", name, err)
	}
	low, err := strconv.ParseInt(name[16:], 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected WAL file %q: %w", name, err)
	}
	return high*((1<<32)/segmentSize) + low, nil
}
