package stellarjay

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kyle-visner/stellarjay/facts"
)

var batchWriter = Context{Actor: "sync", Role: "writer"}

func factBatch(n int) []AppendOptions {
	batch := make([]AppendOptions, n)
	for i := range batch {
		batch[i] = AppendOptions{
			Type: facts.EventType, EntityID: fmt.Sprintf("business:%d", i), Command: facts.CommandAssert,
			Payload: value("name", fmt.Sprintf("Business %d", i)),
		}
	}
	return batch
}

func nodeFiles(t *testing.T, store *Store) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(store.Dir(), "objects", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestAppendBatchStoresOneEventPerRecordInOrder(t *testing.T) {
	dir := t.TempDir()
	store := openEraseStore(t, dir)
	first := addFact(t, store, "business:old", value("name", "Old"))
	batch := factBatch(50)
	batch[7].RequestID, batch[7].RequestHash = "import-7", "content-7"
	hashes, err := store.AppendBatchAt(batchWriter, batch, first)
	if err != nil {
		t.Fatal(err)
	}
	// A later batch can undo one event of an earlier one.
	undo := AppendOptions{Type: facts.EventType, EntityID: "business:3", Command: facts.CommandRetract, Payload: facts.Payload{Retracts: hashes[3]}}
	more, err := store.AppendBatchAt(batchWriter, []AppendOptions{undo}, hashes[49])
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{first}, hashes...), more...)

	for _, reopened := range []bool{false, true} {
		if reopened {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = openEraseStore(t, dir)
		}
		requireVerified(t, store)
		if !reflect.DeepEqual(store.history, want) {
			t.Fatalf("reopened=%v: history is not in batch order", reopened)
		}
		for i, hash := range hashes {
			node, payload, err := store.Event(hash)
			if err != nil {
				t.Fatal(err)
			}
			if node.EntityID != batch[i].EntityID || node.Actor != "sync" || !strings.Contains(string(payload), fmt.Sprintf("Business %d\"", i)) {
				t.Fatalf("event %d = %+v %s", i, node, payload)
			}
		}
		hash, replayed, err := store.AppendIdempotent(batchWriter, batch[7], more[0], "import-7", "content-7")
		if err != nil || !replayed || hash != hashes[7] {
			t.Fatalf("retry of a batched request = %s %v %v", hash, replayed, err)
		}
	}

	// One event of a batch can be erased alone.
	mustErase(t, store, EraseRequest{EntityIDs: []string{"business:9"}})
	requireBlank(t, store, hashes[9])
	if _, payload, err := store.Event(hashes[10]); err != nil || !strings.Contains(string(payload), "Business 10") {
		t.Fatalf("the next event of the batch = %s %v", payload, err)
	}
	requireVerified(t, store)
}

func TestAppendBatchRefusesAllOrNothing(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	addFact(t, store, "person:closed", value("name", "Ada"))
	if _, _, err := store.AppendIdempotent(batchWriter, factBatch(1)[0], store.indexedRoot(), "used", "x"); err != nil {
		t.Fatal(err)
	}
	mustErase(t, store, EraseRequest{EntityIDs: []string{"person:closed"}})
	root, files := store.indexedRoot(), nodeFiles(t, store)

	change := func(edit func(*AppendOptions)) []AppendOptions {
		batch := factBatch(5)
		batch[1].RequestID = "twice"
		edit(&batch[3])
		return batch
	}
	for name, tc := range map[string]struct {
		batch []AppendOptions
		root  string
		code  ErrorCode
	}{
		"stale root":       {factBatch(5), "", ErrConflict},
		"no type":          {change(func(o *AppendOptions) { o.Type = " " }), root, ErrValidation},
		"reserved type":    {change(func(o *AppendOptions) { o.Type = reservedTypePrefix + "x" }), root, ErrValidation},
		"erased entity":    {change(func(o *AppendOptions) { o.EntityID = "person:closed" }), root, ErrErased},
		"used request":     {change(func(o *AppendOptions) { o.RequestID = "used" }), root, ErrConflict},
		"repeated request": {change(func(o *AppendOptions) { o.RequestID = "twice" }), root, ErrConflict},
	} {
		t.Run(name, func(t *testing.T) {
			hashes, err := store.AppendBatchAt(batchWriter, tc.batch, tc.root)
			requireCode(t, err, tc.code)
			if name != "stale root" && !strings.Contains(err.Error(), "event 4 of the batch") {
				t.Errorf("the error does not name the event: %v", err)
			}
			if hashes != nil || store.indexedRoot() != root || nodeFiles(t, store) != files {
				t.Error("the refused batch left something behind")
			}
		})
	}
	bad := change(func(o *AppendOptions) { o.Payload = func() {} })
	if _, err := store.AppendBatchAt(batchWriter, bad, root); err == nil || nodeFiles(t, store) != files {
		t.Fatalf("payload that is not JSON: %v", err)
	}
	if hashes, err := store.AppendBatchAt(batchWriter, nil, root); err != nil || len(hashes) != 0 || store.indexedRoot() != root {
		t.Fatalf("empty batch = %v %v", hashes, err)
	}
	if _, err := store.AppendBatchAt(batchWriter, factBatch(5), root); err != nil {
		t.Fatal(err)
	}
	requireVerified(t, store)
}

// The clock is read while a batch is prepared, which lets a test break the disk
// between the checks and the writes.
func TestAppendBatchCleansUpAfterDiskErrors(t *testing.T) {
	for _, broken := range []string{"objects", "refs"} {
		t.Run(broken, func(t *testing.T) {
			store := openEraseStore(t, t.TempDir())
			path := filepath.Join(store.Dir(), broken)
			moved := false
			store.SetClock(func() time.Time {
				if !moved {
					moved = true
					if err := os.Rename(path, path+".away"); err != nil {
						t.Error(err)
					}
				}
				return time.Now()
			})
			if _, err := store.AppendBatchAt(batchWriter, factBatch(40), ""); err == nil {
				t.Fatal("the batch did not fail")
			}
			if err := os.Rename(path+".away", path); err != nil {
				t.Fatal(err)
			}
			if files := nodeFiles(t, store); files != 0 || store.indexedRoot() != "" {
				t.Fatalf("%d files left, root %q", files, store.indexedRoot())
			}
			if _, err := store.AppendBatchAt(batchWriter, factBatch(40), ""); err != nil {
				t.Fatal(err)
			}
			requireVerified(t, store)
		})
	}
}

// A process killed while it writes batches must leave whole batches only.
func TestAppendBatchSurvivesKill(t *testing.T) {
	const size = 25
	if dir := os.Getenv("STELLARJAY_TEST_KILL_DIR"); dir != "" {
		store := openEraseStore(t, dir)
		for {
			if _, err := store.AppendBatchAt(batchWriter, factBatch(size), store.indexedRoot()); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := t.TempDir()
	openEraseStore(t, dir).Close()
	written := 0
	for i := range 6 {
		child := exec.Command(os.Args[0], "-test.run=^TestAppendBatchSurvivesKill$")
		child.Env = append(os.Environ(), "STELLARJAY_TEST_KILL_DIR="+dir)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(150+37*i) * time.Millisecond)
		_ = child.Process.Kill()
		_ = child.Wait()

		store := openEraseStore(t, dir)
		requireVerified(t, store)
		if len(store.history)%size != 0 || len(store.history) < written {
			t.Fatalf("history holds %d events after a kill, %d before it", len(store.history), written)
		}
		written = len(store.history)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if written == 0 {
		t.Skip("no batch finished before a kill on this machine")
	}
}

func BenchmarkImport(b *testing.B) {
	batch := factBatch(1000)
	b.Run("OneByOne", func(b *testing.B) {
		for range b.N {
			store := newBenchmarkStellarJayStore(b)
			for _, event := range batch {
				if _, err := store.Append(batchWriter, event); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	b.Run("Batch", func(b *testing.B) {
		for range b.N {
			store := newBenchmarkStellarJayStore(b)
			if _, err := store.AppendBatchAt(batchWriter, batch, ""); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestAppendRefusesUsedRequestID(t *testing.T) {
	dir := t.TempDir()
	store := openEraseStore(t, dir)
	event := factBatch(1)[0]
	event.RequestID, event.RequestHash = "import-1", "content"
	if _, err := store.Append(batchWriter, event); err != nil {
		t.Fatal(err)
	}
	_, err := store.Append(batchWriter, event)
	requireCode(t, err, ErrConflict)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	requireVerified(t, openEraseStore(t, dir))
}
