package job

import (
	"testing"

	"bestgres/api/v1"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func TestVacuumStatement(t *testing.T) {
	for want, options := range map[string]v1.VacuumSpec{
		"VACUUM (ANALYZE)":               {},
		"VACUUM":                         {Analyze: ptr.To(false)},
		"VACUUM (FULL, FREEZE, ANALYZE)": {Full: true, Freeze: true, Analyze: ptr.To(true)},
	} {
		if got := vacuumStatement(&options); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestParsePgbench(t *testing.T) {
	const output = `transaction type: <builtin: TPC-B (sort of)>
number of clients: 10
number of transactions actually processed: 9251
number of failed transactions: 2 (0.022%)
latency average = 5.409 ms
latency stddev = 3.1 ms
initial connection time = 21.5 ms
tps = 1843.791234 (without initial connection time)
`
	got, err := parsePgbench(output)
	if err != nil {
		t.Fatal(err)
	}
	want := v1.BenchmarkResult{TransactionsPerSecond: "1843.8", LatencyAverageMs: "5.409", Transactions: 9251, FailedTransactions: 2}
	if *got != want {
		t.Errorf("got %+v, want %+v", *got, want)
	}
	if _, err := parsePgbench("pgbench: nothing"); err == nil {
		t.Error("output without a result was accepted")
	}
}

func TestScaleFactor(t *testing.T) {
	for size, want := range map[string]int64{"1Mi": 1, "150Mi": 10, "15Gi": 1024} {
		if got := scaleFactor(&v1.BenchmarkSpec{DatabaseSize: resource.MustParse(size)}); got != want {
			t.Errorf("%s: got %d, want %d", size, got, want)
		}
	}
}
