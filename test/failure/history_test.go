package main

import (
	"testing"
	"time"
)

const ms = int64(time.Millisecond)

// saw is an operation from start to end that saw the list on the server of the timeline
func saw(kind string, value, start, end, timeline int64, list ...int64) Op {
	return Op{
		Kind: kind, Key: 1, Value: value, Start: start * ms, End: end * ms, Outcome: "ok", Target: "db",
		Length: len(list), Digest: digest(list), Timeline: timeline, Server: string(rune('a' + timeline)),
	}
}

func TestCheckFindsEachViolation(t *testing.T) {
	failed := Op{Kind: "append", Key: 1, Value: 9, Start: 50 * ms, End: 60 * ms, Outcome: "fail"}
	unknown := Op{Kind: "append", Key: 1, Value: 9, Start: 50 * ms, End: 60 * ms, Outcome: "unknown"}
	warned := saw("append", 9, 50, 60, 1, 1, 9)
	warned.Unreplicated = true
	replica := saw("read", 0, 90, 95, 0)
	replica.Replica = true
	otherServer := saw("append", 2, 20, 30, 1, 1, 2)
	otherServer.Server = "z"
	first := saw("append", 1, 0, 10, 1, 1)
	here, there := unknown, unknown // the halves of one transaction
	here.Pair, there.Pair, there.Key = true, true, 2

	tests := []struct {
		name  string
		ops   []Op
		final []int64
		want  Result
	}{
		{"correct history with a failover", []Op{first, saw("append", 2, 20, 30, 2, 1, 2), saw("read", 0, 40, 50, 2, 1, 2), replica},
			[]int64{1, 2}, Result{}},
		{"concurrent operations may see either order", []Op{first, saw("append", 2, 20, 40, 1, 1, 2), saw("read", 0, 21, 45, 1, 1)},
			[]int64{1, 2}, Result{}},
		{"unknown outcome, applied", []Op{first, unknown}, []int64{1, 9}, Result{}},
		{"unknown outcome, not applied", []Op{first, unknown}, []int64{1}, Result{}},
		{"half a transaction", []Op{first, here, there}, []int64{1, 9}, Result{Torn: 1}},
		{"transaction that was not applied", []Op{first, here, there}, []int64{1}, Result{}},
		{"lost write", []Op{first, saw("append", 2, 20, 30, 1, 1, 2)}, []int64{1}, Result{Lost: 1, Vanished: 1}},
		{"lost write in the middle", []Op{first, saw("append", 2, 20, 30, 1, 1, 2), saw("append", 3, 40, 50, 2, 1, 3)},
			[]int64{1, 3}, Result{Lost: 1, Vanished: 1, StaleWrites: 1}},
		{"lost write with a warning", []Op{first, warned}, []int64{1}, Result{LostWithWarning: 1, Vanished: 1}},
		{"failed write that is there", []Op{first, failed}, []int64{1, 9}, Result{Resurrected: 1}},
		{"write applied twice", []Op{first}, []int64{1, 1}, Result{Duplicated: 1}},
		{"stale read", []Op{first, saw("read", 0, 20, 30, 1)}, []int64{1}, Result{StaleReads: 1}},
		{"old primary confirms a write after the new one", []Op{first, saw("append", 2, 20, 30, 2, 1, 2), saw("append", 3, 40, 50, 1, 1, 3)},
			[]int64{1, 2}, Result{Lost: 1, Vanished: 1, StaleWrites: 1, SplitBrainWrites: 1, SplitBrain: 20 * time.Millisecond}},
		{"old primary answers a read after the new one", []Op{first, saw("append", 2, 20, 30, 2, 1, 2), saw("read", 0, 40, 50, 1, 1)},
			[]int64{1, 2}, Result{StaleReads: 1, SplitBrainReads: 1}},
		{"two servers on one timeline", []Op{first, otherServer}, []int64{1, 2}, Result{SharedTimelines: 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := check(test.ops, map[int64][]int64{1: test.final}, "db")
			got.Acknowledged, got.Unknown, got.Reads, got.Timelines, got.Outage, got.Examples = 0, 0, 0, 0, 0, nil
			if g, w := *got, test.want; !equal(g, w) {
				t.Errorf("got  %+v\nwant %+v", g, w)
			}
		})
	}
}

func equal(a, b Result) bool {
	a.Examples, b.Examples = nil, nil
	return a.Lost == b.Lost && a.LostWithWarning == b.LostWithWarning && a.Resurrected == b.Resurrected &&
		a.Torn == b.Torn && a.Duplicated == b.Duplicated && a.Vanished == b.Vanished && a.StaleReads == b.StaleReads &&
		a.StaleWrites == b.StaleWrites && a.SplitBrainWrites == b.SplitBrainWrites &&
		a.SplitBrainReads == b.SplitBrainReads && a.SplitBrain == b.SplitBrain && a.SharedTimelines == b.SharedTimelines
}

func TestCheckMeasuresOutage(t *testing.T) {
	ops := []Op{saw("append", 1, 0, 10, 1, 1), saw("append", 2, 20, 4000, 2, 1, 2)}
	if got := check(ops, map[int64][]int64{1: {1, 2}}, "db").Outage; got != 3990*time.Millisecond {
		t.Errorf("got an outage of %v", got)
	}
	ops = append(ops, Op{Kind: "append", Target: "db", Start: 9000 * ms, End: 9990 * ms, Outcome: "fail"})
	if got := check(ops, map[int64][]int64{1: {1, 2}}, "db").Outage; got != 5990*time.Millisecond {
		t.Errorf("got %v for an outage that has not ended", got)
	}
}

func TestCheckCountsRefusedLogins(t *testing.T) {
	refused := Op{Kind: "append", Outcome: "fail", Error: "connect: FATAL: password authentication failed (SQLSTATE 28P01)"}
	untrusted := Op{Kind: "append", Outcome: "fail", Error: "connect: tls error: x509: certificate signed by unknown authority"}
	other := Op{Kind: "append", Outcome: "fail", Error: "connect: connection refused"}
	if got := check([]Op{refused, untrusted, other}, nil, "db"); got.Refused != 1 || got.Untrusted != 1 {
		t.Errorf("got %d refused and %d untrusted", got.Refused, got.Untrusted)
	}
	behind := refused
	behind.Target = "db-1"
	if got := check([]Op{refused, behind}, nil, "db", "db-0", "db-1"); got.Refused != 1 {
		t.Errorf("got %d refused, but an instance that is behind does not count", got.Refused)
	}
}
