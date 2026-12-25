package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testSegmentSize = 1 << 20

func lsn(segment, offset int64) topology.LSN { return topology.LSN(segment*testSegmentSize + offset) }

func walName(segment int64) string {
	return topology.SegmentName("00000001", segment, testSegmentSize)
}

// newGate returns a gate whose source has the segments 1 to newest. Restore point a is in segment 3, b in 5.
func newGate(t *testing.T, newest int64) (*walGate, *int) {
	t.Helper()
	fetched := 0
	return &walGate{
		dir: t.TempDir(),
		fetch: func(name, destination string) error {
			fetched++
			if !walFileName.MatchString(name) {
				return os.WriteFile(destination, []byte("history"), 0o600)
			}
			if number, err := topology.SegmentNumber(name, testSegmentSize); err != nil || number > newest {
				return errors.Join(err, errors.New("not there yet"))
			}
			return os.WriteFile(destination, bytes.Repeat([]byte{7}, testSegmentSize), 0o600)
		},
		dump: func(_ string, _ *topology.StandbyTarget, w io.Writer) error {
			_, err := fmt.Fprintf(w, `rmgr: XLOG        len (rec/tot):     98/    98, tx:          0, lsn: %s, prev 0/00000028, desc: RESTORE_POINT other-a
rmgr: XLOG        len (rec/tot):     98/    98, tx:          0, lsn: %s, prev 0/00000028, desc: RESTORE_POINT a
rmgr: Heap        len (rec/tot):     54/    54, tx:        752, lsn: %s, prev 0/00000028, desc: INSERT off: 2, flags: 0x00
rmgr: XLOG        len (rec/tot):     98/    98, tx:          0, lsn: %s, prev 0/00000028, desc: RESTORE_POINT b
rmgr: XLOG        len (rec/tot):     24/    24, tx:          0, lsn: %s, prev 0/00000028, desc: SWITCH
`, lsn(3, 80), lsn(3, 100), lsn(3, 200), lsn(5, 300), lsn(5, 400))
			return err
		},
	}, &fetched
}

func setGate(t *testing.T, g *walGate, name string, from, to int64) {
	t.Helper()
	target := topology.StandbyTarget{Name: name, SegmentSize: testSegmentSize, StandbyPosition: topology.StandbyPosition{
		Timeline: "00000001", From: lsn(from, 10), To: lsn(to, 0),
	}}
	if err := writeJSON(filepath.Join(g.dir, gateTargetFile), target); err != nil {
		t.Fatal(err)
	}
}

func TestWALAfterTheRestorePointIsHeldBack(t *testing.T) {
	g, fetched := newGate(t, 6)
	destination := filepath.Join(t.TempDir(), "RECOVERYXLOG")
	expect := func(segment int64, usable int) {
		t.Helper()
		os.Remove(destination)
		err := g.get(walName(segment), destination)
		if usable == 0 {
			if !errors.Is(err, errHeld) {
				t.Errorf("segment %d was not held back: %v", segment, err)
			}
			if _, err := os.Stat(destination); err == nil {
				t.Errorf("segment %d was handed out", segment)
			}
			return
		}
		if err != nil {
			t.Fatalf("segment %d: %v", segment, err)
		}
		content, err := os.ReadFile(destination)
		if err != nil {
			t.Fatal(err)
		}
		want := append(bytes.Repeat([]byte{7}, usable), make([]byte, testSegmentSize-usable)...)
		if !bytes.Equal(content, want) {
			t.Errorf("segment %d has %d bytes, %d of them usable, expected %d", segment, len(content), bytes.Count(content, []byte{7}), usable)
		}
	}

	expect(1, 0) // before there is any target
	if err := g.get("00000002.history", destination); err != nil {
		t.Errorf("a timeline history was held back: %v", err)
	}
	setGate(t, g, "a", 2, 4)
	expect(1, testSegmentSize)
	expect(2, testSegmentSize)
	expect(3, 200)
	expect(4, 0)
	before := *fetched
	expect(3, 200)
	if *fetched != before {
		t.Error("the same file was fetched again")
	}

	setGate(t, g, "b", 5, 6)
	expect(3, testSegmentSize)
	expect(4, testSegmentSize)
	expect(5, 400)
	expect(6, 0)
	if cut, _ := filepath.Glob(filepath.Join(g.dir, "cut-*")); len(cut) != 1 {
		t.Errorf("old files were kept: %v", cut)
	}
}

func TestNothingIsHandedOutUntilTheRestorePointIsFound(t *testing.T) {
	for name, target := range map[string]func(g *walGate){
		"WAL is missing":             func(g *walGate) { setGate(t, g, "b", 5, 8) },
		"restore point is missing":   func(g *walGate) { setGate(t, g, "c", 5, 6) },
		"next record is not known":   func(g *walGate) { setGate(t, g, "b", 5, 6); g.dump = shortDump },
		"the dump failed on the way": func(g *walGate) { setGate(t, g, "b", 5, 6); g.dump = failedDump },
	} {
		t.Run(name, func(t *testing.T) {
			g, _ := newGate(t, 6)
			target(g)
			destination := filepath.Join(t.TempDir(), "RECOVERYXLOG")
			if err := g.get(walName(5), destination); err == nil {
				t.Error("WAL was handed out")
			}
			if left, _ := filepath.Glob(filepath.Join(g.dir, "locate-*")); len(left) > 0 {
				t.Errorf("temporary files were left: %v", left)
			}
		})
	}
}

func shortDump(_ string, _ *topology.StandbyTarget, w io.Writer) error {
	_, err := fmt.Fprintln(w, "rmgr: XLOG len (rec/tot): 98/98, tx: 0, lsn: 0/00500064, prev 0/00000028, desc: RESTORE_POINT b")
	return err
}

func failedDump(string, *topology.StandbyTarget, io.Writer) error {
	return errors.New("invalid record")
}

func TestWALPositions(t *testing.T) {
	position, err := topology.ParseLSN("1/A5000060")
	if err != nil || position.String() != "1/A5000060" {
		t.Errorf("got %s, %v", position, err)
	}
	for _, size := range []int64{1 << 20, 16 << 20, 1 << 30} {
		name := topology.SegmentName("0000000A", int64(position)/size, size)
		if number, err := topology.SegmentNumber(name, size); err != nil || number != int64(position)/size {
			t.Errorf("%d: %s became %d, %v", size, name, number, err)
		}
	}
	if name := topology.SegmentName("00000001", int64(position)/(16<<20), 16<<20); name != "0000000100000001000000A5" {
		t.Errorf("got %s", name)
	}
	for _, bad := range []string{"", "5", "x/1", "1/100000000"} {
		if _, err := topology.ParseLSN(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestCoordinatorFindsTheNewestRestorePoint(t *testing.T) {
	repository := map[string]string{"0000000100000000": "000000010000000000000003-0123456789abcdef.zst\n"}
	add := func(name string, position topology.LSN) {
		point := &topology.StandbyPoint{Name: name, SegmentSize: 16 << 20, Members: []topology.StandbyPosition{{Path: "/source", Timeline: "00000001"}}}
		file := standbyPointFileName(point, position)
		if !standbyPointFile.MatchString(file) {
			t.Fatalf("%s would not be found", file)
		}
		repository[file[:16]] += file + "\n"
		repository[file] = fmt.Sprintf(`{"name":%q,"members":[{"path":"/source"}]}`, name)
	}

	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "dr", Namespace: "ns", Annotations: map[string]string{topology.StandbyTargetAnnotation: `{"name":"a","from":"0/10","to":"0/20"}`},
	}}
	published := []string{}
	r := &standbyGateRunner{
		Client:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build(),
		cluster:     types.NamespacedName{Name: "dr", Namespace: "ns"},
		coordinator: true,
		dir:         filepath.Join(t.TempDir(), "gate"),
		pgbackrest: func(args ...string) (string, error) {
			path := args[len(args)-1]
			switch {
			case path == "info":
				return `[{"name":"db","archive":[{"id":"18-1","min":"000000010000000000000001","max":"000000010000000000000003"}]}]`, nil
			case strings.HasSuffix(path, "/18-1"):
				return "0000000100000000\n0000000100000001\n00000002.history\n", nil
			}
			return repository[filepath.Base(path)], nil
		},
		publish: func(_ context.Context, point string) error { published = append(published, point); return nil },
	}
	step := func(want int, newest string) {
		t.Helper()
		r.nextSearch = time.Time{}
		if done, err := r.step(context.Background()); err != nil || done {
			t.Fatalf("done %v, error %v", done, err)
		}
		if len(published) != want || want > 0 && !strings.Contains(published[want-1], fmt.Sprintf(`"name":%q`, newest)) {
			t.Errorf("published %v, expected %d with %s last", published, want, newest)
		}
	}

	step(0, "")
	if !r.nextSearch.After(time.Now().Add(standbySearchInterval)) {
		t.Error("a source without restore points is searched too often")
	}
	add("a", 0x3000128)
	repository["0000000100000000"] += "000000010000000000000004.00000028.backup\n" // a real label
	step(1, "a")
	step(1, "a")
	add("b", 0x5000000)
	step(2, "b")
	add("c", 0x1_02000000)
	step(3, "c")

	target := &topology.StandbyTarget{}
	if found, err := readJSON(filepath.Join(r.dir, gateTargetFile), target); err != nil || !found || target.Name != "a" {
		t.Errorf("the target file has %+v, %v", target, err)
	}
	cluster = &bestgresv1.BGCluster{}
	if err := r.Get(context.Background(), r.cluster, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Standby = &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoted}
	if err := r.Status().Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if done, err := r.step(context.Background()); err != nil || !done {
		t.Errorf("the search went on after the promotion: %v", err)
	}
}
