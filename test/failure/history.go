package main

import (
	"encoding/binary"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"time"
)

// Op is one operation of a client. Times are nanoseconds since 1970 on the clock of the client pod.
type Op struct {
	Worker int    `json:"w"`
	Target string `json:"target"` // the Service the worker connects to
	Kind   string `json:"kind"`   // append or read
	Key    int64  `json:"k"`
	Value  int64  `json:"v,omitempty"` // appended value, unique in a run
	Start  int64  `json:"start"`
	End    int64  `json:"end"`
	// Pair: the transaction also appended the value to another list, which may be on another worker
	Pair bool `json:"pair,omitempty"`
	// Outcome is ok, fail (certainly not applied) or unknown (may or may not be applied)
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
	// Unreplicated: the server said the commit worked, but warned that no standby confirmed it
	Unreplicated bool `json:"unreplicated,omitempty"`

	// What a successful operation saw: the list of the key, as its length and digest, and the server
	Length   int    `json:"n,omitempty"`
	Digest   uint64 `json:"digest,omitempty"`
	Timeline int64  `json:"tl,omitempty"`
	Server   string `json:"server,omitempty"`
	Replica  bool   `json:"replica,omitempty"`
}

// digest identifies the content of a list
func digest(list []int64) uint64 {
	h := fnv.New64a()
	var b [8]byte
	for _, v := range list {
		binary.LittleEndian.PutUint64(b[:], uint64(v))
		h.Write(b[:])
	}
	return h.Sum64()
}

// Result is what the history proves. Every violation is counted, and the first few are kept.
type Result struct {
	Acknowledged int // confirmed writes
	Unknown      int // writes with an unknown outcome
	Refused      int // logins with a password that the server did not accept, through a Service for applications
	Untrusted    int // connections to a server whose certificate the client did not trust
	Reads        int

	// Lost: confirmed without a warning, but missing at the end
	Lost int
	// LostWithWarning: confirmed with a warning that no standby has it, and missing at the end
	LostWithWarning int
	// Resurrected: reported as failed, but there at the end
	Resurrected int
	// Torn: transactions of which only one half is there at the end
	Torn int
	// Duplicated: in the final list more than once
	Duplicated int
	// Vanished: an operation on a primary saw a list that is not a prefix of the final one, so it saw
	// data that was rolled back later, or missed data that was there before
	Vanished int
	// StaleReads: a read on a primary missed a write that was confirmed or seen before it started
	StaleReads int
	// StaleWrites: the same for the list that a confirmed write saw
	StaleWrites int
	// SplitBrainWrites: confirmed by an old primary after a newer one had confirmed something
	SplitBrainWrites int
	// SplitBrainReads: the same for reads
	SplitBrainReads int
	// SplitBrain is the longest time that an old primary kept confirming writes next to a newer one
	SplitBrain time.Duration
	// SharedTimelines: timelines on which more than one server confirmed writes
	SharedTimelines int

	Timelines int
	// Outage is the longest time without a confirmed write through the main Service
	Outage time.Duration

	Examples []string
}

// Safe tells whether the history has no violation at all. Reads of an old primary are not part of
// it, because no replication mode prevents them.
func (r *Result) Safe() bool {
	return r.Lost+r.Resurrected+r.Torn+r.Duplicated+r.SharedTimelines+r.SplitBrainWrites+r.StaleWrites == 0
}

func (r *Result) example(kind string, op Op) {
	seen := 0
	for _, e := range r.Examples {
		if len(e) >= len(kind) && e[:len(kind)] == kind {
			seen++
		}
	}
	if seen < 5 {
		r.Examples = append(r.Examples, kind+": "+describe(op))
	}
}

// check compares the history of a run with the lists that the primary holds after it.
//
// The clients append unique values to lists, and each append returns the list it made. In a correct
// database everything any client ever saw of a list is a prefix of the final list, nothing confirmed is
// missing from it, and an operation sees everything that was confirmed before it started.
//
// An old primary that returns does not know a password that changed while it was away, until it has caught up. So
// logins that only one of the instances refused, asked by its own address, do not count.
func check(ops []Op, final map[int64][]int64, service string, instances ...string) *Result {
	r := &Result{}
	ops = append([]Op{}, ops...)
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].Start < ops[j].Start })

	type entry struct{ key, value int64 }
	count := map[entry]int{}
	for key, list := range final {
		for _, v := range list {
			count[entry{key, v}]++
			if count[entry{key, v}] == 2 {
				r.Duplicated++
			}
		}
	}
	halves := map[int64]bool{} // whether the first half of a pair is there
	prefixes := map[int64][]uint64{}
	isPrefix := func(op Op) bool {
		list := final[op.Key]
		if op.Length > len(list) {
			return false
		}
		if prefixes[op.Key] == nil {
			all := make([]uint64, len(list)+1)
			for n := range all {
				all[n] = digest(list[:n])
			}
			prefixes[op.Key] = all
		}
		return prefixes[op.Key][op.Length] == op.Digest
	}

	for _, op := range ops {
		if op.Outcome != "ok" {
			if strings.Contains(op.Error, "28P01") || strings.Contains(op.Error, "authentication failed") {
				if !slices.Contains(instances, op.Target) {
					r.Refused++
					r.example("refused", op)
				}
			} else if strings.Contains(op.Error, "x509") {
				r.Untrusted++
				r.example("untrusted", op)
			}
		}
		present := count[entry{op.Key, op.Value}] > 0
		if op.Pair {
			if first, seen := halves[op.Value]; seen && first != present {
				r.Torn++
				r.example("torn", op)
			}
			halves[op.Value] = present
		}
		switch {
		case op.Kind == "read":
			if op.Outcome == "ok" {
				r.Reads++
			}
		case op.Outcome == "unknown":
			r.Unknown++
		case op.Outcome == "fail":
			if present {
				r.Resurrected++
				r.example("resurrected", op)
			}
		default:
			r.Acknowledged++
			if !present && op.Unreplicated {
				r.LostWithWarning++
				r.example("lost with a warning", op)
			} else if !present {
				r.Lost++
				r.example("lost", op)
			}
		}
		if op.Outcome == "ok" && !op.Replica && !isPrefix(op) {
			r.Vanished++
		}
	}

	r.checkOrder(ops)
	r.checkTimelines(ops)
	r.checkOutage(ops, service)
	return r
}

// checkOrder finds operations that missed something which was already known when they started
func (r *Result) checkOrder(ops []Op) {
	byEnd := successful(ops)
	known := map[int64]int{} // longest list seen so far, by key
	next := 0
	for _, op := range ops {
		if op.Outcome != "ok" || op.Replica {
			continue
		}
		for ; next < len(byEnd) && byEnd[next].End < op.Start; next++ {
			known[byEnd[next].Key] = max(known[byEnd[next].Key], byEnd[next].Length)
		}
		if op.Kind == "read" && op.Length < known[op.Key] {
			r.StaleReads++
			r.example("stale read", op)
		}
		if op.Kind == "append" && op.Length <= known[op.Key] {
			r.StaleWrites++
			r.example("stale write", op)
		}
	}
}

// checkTimelines finds two primaries at work. Each promotion starts a new timeline, so an old primary
// is one that confirms something on a lower timeline than was already confirmed on.
func (r *Result) checkTimelines(ops []Op) {
	writers := map[int64]map[string]bool{}
	firstEnd := map[int64]int64{} // when each timeline first confirmed a write
	for _, op := range successful(ops) {
		if op.Kind != "append" {
			continue
		}
		if writers[op.Timeline] == nil {
			writers[op.Timeline] = map[string]bool{}
			firstEnd[op.Timeline] = op.End
		}
		writers[op.Timeline][op.Server] = true
	}
	r.Timelines = len(writers)
	for _, servers := range writers {
		if len(servers) > 1 {
			r.SharedTimelines++
		}
	}
	for _, op := range ops {
		if op.Outcome != "ok" || op.Replica {
			continue
		}
		for timeline, since := range firstEnd {
			if op.Timeline >= timeline || op.Start <= since {
				continue
			}
			if op.Kind == "append" {
				r.SplitBrainWrites++
				r.SplitBrain = max(r.SplitBrain, time.Duration(op.End-since))
				r.example("split brain write", op)
			} else {
				r.SplitBrainReads++
			}
			break
		}
	}
}

func (r *Result) checkOutage(ops []Op, service string) {
	last := int64(0)
	for _, op := range successful(ops) {
		if op.Kind != "append" || op.Target != service {
			continue
		}
		if last > 0 {
			r.Outage = max(r.Outage, time.Duration(op.End-last))
		}
		last = op.End
	}
	for _, op := range ops { // the last one may have no end
		if last > 0 {
			r.Outage = max(r.Outage, time.Duration(op.End-last))
		}
	}
}

// successful returns the operations that a primary confirmed, by the time they ended
func successful(ops []Op) []Op {
	var result []Op
	for _, op := range ops {
		if op.Outcome == "ok" && !op.Replica {
			result = append(result, op)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].End < result[j].End })
	return result
}
