package stellarjay

import (
	"archive/tar"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kyle-visner/stellarjay/facts"
)

var (
	eraseTestKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
	eraser       = Context{Actor: "privacy-agent", Role: EraserRole}
)

func openEraseStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := OpenStoreWithDataKey(dir, eraseTestKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func addFact(t *testing.T, store *Store, entityID string, payload facts.Payload) string {
	t.Helper()
	root, err := store.CurrentRoot()
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("request-%d", len(store.history))
	hash, _, err := store.AppendIdempotent(Context{Actor: "agent", Role: "writer"}, AppendOptions{
		Type: facts.EventType, EntityID: entityID, Command: facts.CommandAssert, Payload: payload,
	}, root, id, "content-"+id)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func value(predicate, text string) facts.Payload {
	raw, _ := json.Marshal(text)
	return facts.Payload{Predicate: predicate, Value: raw}
}

func mustErase(t *testing.T, store *Store, request EraseRequest) (ErasePlan, EraseResult) {
	t.Helper()
	plan, err := store.PlanErase(request)
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.Erase(eraser, request, plan.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	return plan, result
}

func requireCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	var appErr *AppError
	if !errors.As(err, &appErr) || appErr.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func rawNode(t *testing.T, store *Store, hash string) string {
	t.Helper()
	raw, err := os.ReadFile(store.NodePath(hash))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func requireBlank(t *testing.T, store *Store, hashes ...string) {
	t.Helper()
	for _, hash := range hashes {
		raw := rawNode(t, store, hash)
		if strings.Contains(raw, "sealed_payload") || strings.Contains(raw, "request_hash") {
			t.Fatalf("event %s still has contents: %s", hash, raw)
		}
	}
}

func requireVerified(t *testing.T, store *Store) {
	t.Helper()
	if _, _, err := store.VerifyAll(); err != nil {
		t.Fatal(err)
	}
}

func copyStore(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), raw, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func targetIDs(plan ErasePlan) map[string]string {
	out := map[string]string{}
	for _, event := range plan.Events {
		out[event.EventID] = event.Reason
	}
	return out
}

func TestEraseEntityKeepsHistoryAndRemovesContents(t *testing.T) {
	dir := t.TempDir()
	store := openEraseStore(t, dir)
	email := addFact(t, store, "person:1", value("email", "ada@example.com"))
	other := addFact(t, store, "person:2", value("email", "bob@example.com"))
	phone := addFact(t, store, "person:1", value("phone", "206-555-0100"))
	if err := store.WriteNamedRef("before", phone); err != nil {
		t.Fatal(err)
	}
	request := EraseRequest{EntityIDs: []string{"person:1"}, Reference: "ticket-7"}
	plan, err := store.PlanErase(request)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(targetIDs(plan), map[string]string{email: EraseReasonRequested, phone: EraseReasonRequested}) ||
		!reflect.DeepEqual(plan.ClosesEntities, []string{"person:1"}) {
		t.Fatalf("plan = %+v", plan)
	}
	if !strings.Contains(rawNode(t, store, email), "sealed_payload") {
		t.Fatal("a preview erased something")
	}
	_, err = store.Erase(eraser, request, "plan:other")
	requireCode(t, err, ErrConflict)
	_, err = store.Erase(eraser, request, "")
	requireCode(t, err, ErrValidation)

	result, err := store.Erase(eraser, request, plan.PlanID)
	if err != nil || result.Erased != 2 || len(result.Records) != 1 || result.Replayed {
		t.Fatalf("result = %+v err=%v", result, err)
	}
	again, err := store.Erase(eraser, request, plan.PlanID)
	if err != nil || !again.Replayed || again.Erased != 2 || again.Root != result.Root {
		t.Fatalf("repeat = %+v err=%v", again, err)
	}

	check := func(store *Store) {
		t.Helper()
		requireBlank(t, store, email, phone)
		requireVerified(t, store)
		if present, err := store.ContainsRoot(phone); err != nil || !present {
			t.Fatalf("earlier root is gone: %v %v", present, err)
		}
		if root, err := store.NamedRef("before"); err != nil || root != phone {
			t.Fatalf("named ref = %s err=%v", root, err)
		}
		root, _ := store.CurrentRoot()
		payloads, err := store.EventPayloads([]string{email, other, result.Records[0]}, root)
		if err != nil {
			t.Fatal(err)
		}
		if !payloads[0].Erased || string(payloads[0].Payload) != "null" || payloads[1].Erased || !strings.Contains(string(payloads[1].Payload), "bob") {
			t.Fatalf("payloads = %+v", payloads)
		}
		if record := string(payloads[2].Payload); !strings.Contains(record, email) || !strings.Contains(record, "ticket-7") || strings.Contains(record, "salt") {
			t.Fatalf("record = %s", record)
		}
		page, err := store.MetadataEventPageAt("", "", 10)
		if err != nil || !page.Nodes[0].Erased || page.Nodes[1].Erased || page.Nodes[0].EntityID != "person:1" {
			t.Fatalf("page = %+v err=%v", page, err)
		}
		// Neither a retry nor a new import brings the person back.
		_, _, err = store.AppendIdempotent(Context{Actor: "agent"}, AppendOptions{Type: facts.EventType, Payload: 1}, root, "request-0", "content-request-0")
		requireCode(t, err, ErrErased)
		_, err = store.Append(Context{Actor: "agent"}, AppendOptions{Type: facts.EventType, EntityID: " person:1 ", Payload: 1})
		requireCode(t, err, ErrErased)
	}
	check(store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openEraseStore(t, dir)
	check(store)
	again, err = store.Erase(eraser, request, plan.PlanID)
	if err != nil || !again.Replayed || again.Erased != 2 {
		t.Fatalf("repeat after reopen = %+v err=%v", again, err)
	}

	if _, err := store.ReopenEntity(eraser, "person:1", "rejoined"); err != nil {
		t.Fatal(err)
	}
	_, err = store.ReopenEntity(eraser, "person:1", "")
	requireCode(t, err, ErrNotFound)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openEraseStore(t, dir)
	rejoined := addFact(t, store, "person:1", value("email", "ada@new.example"))
	requireBlank(t, store, email)
	mustErase(t, store, request)
	requireBlank(t, store, rejoined)
	requireVerified(t, store)
}

func TestEraseFinishesAfterCrash(t *testing.T) {
	dir := t.TempDir()
	store := openEraseStore(t, dir)
	hash := addFact(t, store, "person:1", value("email", "ada@example.com"))
	request := EraseRequest{EntityIDs: []string{"person:1"}}
	plan, err := store.PlanErase(request)
	if err != nil {
		t.Fatal(err)
	}
	crash := errors.New("crash")
	store.afterEraseRecord = func() error { return crash }
	if _, err := store.Erase(eraser, request, plan.PlanID); !errors.Is(err, crash) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(rawNode(t, store, hash), "sealed_payload") {
		t.Fatal("the crash came too late to test anything")
	}
	if _, _, err := store.VerifyAll(); err == nil {
		t.Fatal("verify passed while erased contents remain")
	}
	contents := rawNode(t, store, hash)

	// Repeating the same call finishes it without a restart.
	store.afterEraseRecord = nil
	if result, err := store.Erase(eraser, request, plan.PlanID); err != nil || !result.Replayed {
		t.Fatalf("result = %+v err=%v", result, err)
	}
	requireBlank(t, store, hash)

	// So does the next open.
	if err := os.WriteFile(store.NodePath(hash), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openEraseStore(t, dir)
	requireBlank(t, store, hash)
	requireVerified(t, store)
}

func TestVerifyCatchesTamperingAroundErasures(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	erased := addFact(t, store, "person:1", value("email", "ada@example.com"))
	kept := addFact(t, store, "person:2", value("email", "bob@example.com"))
	mustErase(t, store, EraseRequest{EntityIDs: []string{"person:1"}})

	original := rawNode(t, store, erased)
	edited := strings.Replace(original, `"actor": "agent"`, `"actor": "other"`, 1)
	if edited == original {
		t.Fatal("nothing was edited")
	}
	if err := os.WriteFile(store.NodePath(erased), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := store.VerifyAll()
	requireCode(t, err, ErrIntegrity)
	if err := os.WriteFile(store.NodePath(erased), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	requireVerified(t, store)

	node, err := store.readNode(kept)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(remainder(node, false))
	if err := os.WriteFile(store.NodePath(kept), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.VerifyAll()
	requireCode(t, err, ErrIntegrity)
}

func TestCallersCannotForgeErasures(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	hash := addFact(t, store, "person:1", value("email", "ada@example.com"))
	forged := AppendOptions{Type: EraseType, Command: eraseCommand, Payload: eraseRecord{Events: []erasedEvent{{ID: hash}}}}
	_, err := store.Append(eraser, forged)
	requireCode(t, err, ErrValidation)
	_, err = store.AppendAt(eraser, forged, hash)
	requireCode(t, err, ErrValidation)
	_, _, err = store.AppendIdempotent(eraser, forged, hash, "forged-1", "x")
	requireCode(t, err, ErrValidation)

	_, result := mustErase(t, store, EraseRequest{EventIDs: []string{hash}})
	_, err = store.PlanErase(EraseRequest{EventIDs: result.Records})
	requireCode(t, err, ErrValidation)
	_, err = store.PlanErase(EraseRequest{EventIDs: []string{hash}})
	requireCode(t, err, ErrNotFound)
}

func TestEraseTakesEarlierValuesThatWouldResurface(t *testing.T) {
	currentValues := func(store *Store) []string {
		root, _ := store.CurrentRoot()
		payloads, err := store.EventPayloads(append([]string(nil), store.history...), root)
		if err != nil {
			t.Fatal(err)
		}
		var events []facts.Event
		for i, payload := range payloads {
			events = append(events, facts.Event{Hash: payload.EventID, EntityID: store.metadata[i].EntityID, Payload: payload.Payload})
		}
		out := []string{}
		for _, entity := range facts.Fold(events) {
			for _, fact := range entity.Current {
				out = append(out, string(fact.Value))
			}
		}
		return out
	}
	t.Run("latest of several values", func(t *testing.T) {
		store := openEraseStore(t, t.TempDir())
		first := addFact(t, store, "p", value("phone", "1"))
		second := addFact(t, store, "p", value("phone", "2"))
		corrected := value("phone", "3")
		corrected.Supersedes = second
		third := addFact(t, store, "p", corrected)
		plan, _ := mustErase(t, store, EraseRequest{EventIDs: []string{third}})
		want := map[string]string{first: EraseReasonResurface, second: EraseReasonResurface, third: EraseReasonRequested}
		if !reflect.DeepEqual(targetIDs(plan), want) {
			t.Fatalf("plan = %+v", plan.Events)
		}
		if got := currentValues(store); len(got) != 0 {
			t.Fatalf("current = %v", got)
		}
	})
	t.Run("retraction under another entity", func(t *testing.T) {
		store := openEraseStore(t, t.TempDir())
		wrong := addFact(t, store, "p", value("phone", "1"))
		retraction := addFact(t, store, "q", facts.Payload{Retracts: wrong, Reason: "wrong person"})
		plan, _ := mustErase(t, store, EraseRequest{EventIDs: []string{retraction}})
		if targetIDs(plan)[wrong] != EraseReasonResurface {
			t.Fatalf("plan = %+v", plan.Events)
		}
	})
	t.Run("old value alone", func(t *testing.T) {
		store := openEraseStore(t, t.TempDir())
		old := addFact(t, store, "p", value("phone", "1"))
		addFact(t, store, "p", value("phone", "2"))
		plan, _ := mustErase(t, store, EraseRequest{EventIDs: []string{old}})
		if len(plan.Events) != 1 {
			t.Fatalf("plan = %+v", plan.Events)
		}
		if got := currentValues(store); !reflect.DeepEqual(got, []string{`"2"`}) {
			t.Fatalf("current = %v", got)
		}
	})
}

func TestPlanFindsMentions(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	addFact(t, store, "person:1", value("name", "Ada Lovelace"))
	note := addFact(t, store, "meeting:9", value("note", "Met with ADA  Lovelace & Bob <b@example.com>, call (206) 555-0100"))
	addFact(t, store, "person:2", value("name", "Bob"))
	plan, err := store.PlanErase(EraseRequest{
		EntityIDs: []string{"person:1"}, Mentions: []string{"ada", "206-555-0100", "b@example.com", "nobody"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Events) != 1 || len(plan.Mentions) != 1 || plan.Mentions[0].EventID != note || !reflect.DeepEqual(plan.Mentions[0].Texts, []int{0, 1, 2}) {
		t.Fatalf("plan = %+v", plan)
	}
	_, err = store.PlanErase(EraseRequest{EntityIDs: []string{"person:1"}, Mentions: []string{"a"}})
	requireCode(t, err, ErrValidation)
}

func TestScrubMetadataAlsoAfterAPlainErase(t *testing.T) {
	dir := t.TempDir()
	store := openEraseStore(t, dir)
	hash := addFact(t, store, "ada@example.com", value("name", "Ada"))
	mustErase(t, store, EraseRequest{EventIDs: []string{hash}})
	if !strings.Contains(rawNode(t, store, hash), "ada@example.com") {
		t.Fatal("a plain erase should keep the entity ID")
	}
	mustErase(t, store, EraseRequest{EntityIDs: []string{"ada@example.com"}, ScrubMetadata: true})
	for range 2 {
		for _, id := range store.history {
			if strings.Contains(rawNode(t, store, id), "ada@example.com") {
				t.Fatal("the entity ID is still on disk")
			}
		}
		if store.metadata[0].EntityID != "" {
			t.Fatal("the entity ID is still in memory")
		}
		_, err := store.Append(Context{}, AppendOptions{Type: "fact", EntityID: "ada@example.com", Payload: 1})
		requireCode(t, err, ErrErased)
		requireVerified(t, store)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store = openEraseStore(t, dir)
	}
}

func TestEraseRemovesStrayFiles(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	hash := addFact(t, store, "person:1", value("email", "ada@example.com"))
	dir := filepath.Dir(store.NodePath(hash))
	orphan := filepath.Join(dir, strings.Repeat("a", 64)+".json")
	temporary := filepath.Join(dir, ".stellarjay-node-123")
	for _, path := range []string{orphan, temporary} {
		if err := os.WriteFile(path, []byte(rawNode(t, store, hash)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan, _ := mustErase(t, store, EraseRequest{EventIDs: []string{hash}})
	if plan.StrayFiles != 2 {
		t.Fatalf("stray files = %d", plan.StrayFiles)
	}
	for _, path := range []string{orphan, temporary} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still there", path)
		}
	}
	requireVerified(t, store)
}

func TestEraseMoreEventsThanOneRecordHolds(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	for i := range maxErasePerRecord + 1 {
		if _, err := store.Append(Context{Actor: "agent"}, AppendOptions{Type: "note", EntityID: "person:1", Payload: i}); err != nil {
			t.Fatal(err)
		}
	}
	_, result := mustErase(t, store, EraseRequest{EntityIDs: []string{"person:1"}})
	if result.Erased != maxErasePerRecord+1 || len(result.Records) != 2 {
		t.Fatalf("erased = %d records = %d", result.Erased, len(result.Records))
	}
	requireVerified(t, store)
}

func TestApplyErasuresToARestoredStore(t *testing.T) {
	live := t.TempDir()
	store := openEraseStore(t, live)
	first := addFact(t, store, "person:1", value("email", "ada@example.com"))
	second := addFact(t, store, "carol@example.com", value("name", "Carol"))
	restored := t.TempDir()
	copyStore(t, live, filepath.Join(restored, "store"))
	addFact(t, store, "person:3", value("email", "dan@example.com"))
	mustErase(t, store, EraseRequest{EntityIDs: []string{"person:1", "person:3"}})
	mustErase(t, store, EraseRequest{EntityIDs: []string{"carol@example.com"}, ScrubMetadata: true})
	list, err := store.ExportErasures()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), "carol") || strings.Contains(string(list), strings.TrimPrefix(first, "sha256:")) {
		t.Fatalf("the exported list is readable: %s", list)
	}

	old := openEraseStore(t, filepath.Join(restored, "store"))
	result, err := old.ApplyErasures(Context{Actor: "restore"}, list)
	if err != nil || result.Erased != 2 || result.Closed != 3 || result.Absent != 1 {
		t.Fatalf("result = %+v err=%v", result, err)
	}
	requireBlank(t, old, first, second)
	if strings.Contains(rawNode(t, old, second), "carol") {
		t.Fatal("scrubbing was not repeated")
	}
	requireVerified(t, old)
	_, err = old.Append(Context{}, AppendOptions{Type: "fact", EntityID: "person:3", Payload: 1})
	requireCode(t, err, ErrErased)
	root, _ := old.CurrentRoot()
	result, err = old.ApplyErasures(Context{Actor: "restore"}, list)
	if err != nil || result.Erased != 0 || result.Closed != 0 || result.Root != root {
		t.Fatalf("second run = %+v err=%v", result, err)
	}

	otherKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))
	other, err := OpenStoreWithDataKey(t.TempDir(), otherKey)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_, err = other.ApplyErasures(Context{}, list)
	requireCode(t, err, ErrValidation)
}

func TestMigrateDataKeyCarriesErasures(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	first := addFact(t, store, "person:1", value("email", "ada@example.com"))
	scrubbed := addFact(t, store, "carol@example.com", value("name", "Carol"))
	kept := addFact(t, store, "person:2", value("email", "bob@example.com"))
	mustErase(t, store, EraseRequest{EntityIDs: []string{"person:1"}})
	mustErase(t, store, EraseRequest{EntityIDs: []string{"carol@example.com"}})
	mustErase(t, store, EraseRequest{EntityIDs: []string{"carol@example.com"}, ScrubMetadata: true})
	if _, err := store.ReopenEntity(eraser, "person:1", ""); err != nil {
		t.Fatal(err)
	}

	newKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("n", 32)))
	dir := filepath.Join(t.TempDir(), "migrated")
	info, err := store.MigrateDataKey(dir, newKey)
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenStoreWithDataKey(dir, newKey)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	requireVerified(t, migrated)
	requireBlank(t, migrated, info.HashMap[first], info.HashMap[scrubbed])
	if len(migrated.history) != len(store.history) || !migrated.LastErasure().Equal(store.LastErasure()) {
		t.Fatalf("migrated %d events, want %d", len(migrated.history), len(store.history))
	}
	for _, hash := range migrated.history {
		if strings.Contains(rawNode(t, migrated, hash), "carol") {
			t.Fatal("migration brought back scrubbed metadata")
		}
	}
	node, err := migrated.readNode(info.HashMap[kept])
	if err != nil {
		t.Fatal(err)
	}
	if payload, err := migrated.NodePayload(node); err != nil || !strings.Contains(string(payload), "bob") {
		t.Fatalf("payload = %s err=%v", payload, err)
	}
	_, err = migrated.Append(Context{}, AppendOptions{Type: "fact", EntityID: "carol@example.com", Payload: 1})
	requireCode(t, err, ErrErased)
	if _, err := migrated.Append(Context{}, AppendOptions{Type: "fact", EntityID: "person:1", Payload: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestPayloadReadsDuringErase(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	var hashes []string
	for i := range 50 {
		hashes = append(hashes, addFact(t, store, "person:1", value("note", fmt.Sprint(i))))
	}
	root, _ := store.CurrentRoot()
	done := make(chan error, 1)
	go func() {
		for range 30 {
			if _, err := store.EventPayloads(hashes, root); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	mustErase(t, store, EraseRequest{EntityIDs: []string{"person:1"}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotFinishesAPendingErasureFirst(t *testing.T) {
	store := openEraseStore(t, t.TempDir())
	hash := addFact(t, store, "person:1", value("email", "ada@example.com"))
	request := EraseRequest{EntityIDs: []string{"person:1"}}
	plan, err := store.PlanErase(request)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("disk full")
	store.afterEraseRecord = func() error { return failure }
	if _, err := store.Erase(eraser, request, plan.PlanID); !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	backups := t.TempDir()

	// No archive is written while the contents cannot be removed.
	nodes := filepath.Dir(store.NodePath(hash))
	hidden := nodes + "-hidden"
	if err := os.Rename(nodes, hidden); err != nil {
		t.Fatal(err)
	}
	_, createErr := store.CreateSnapshot(backups)
	_, snapshotErr := store.Snapshot(filepath.Join(backups, "manual.tar.gz"))
	if err := os.Rename(hidden, nodes); err != nil {
		t.Fatal(err)
	}
	if createErr == nil || snapshotErr == nil {
		t.Fatal("a snapshot succeeded with an unfinished erasure")
	}
	if entries, err := os.ReadDir(backups); err != nil || len(entries) != 0 {
		t.Fatalf("archives = %v err=%v", entries, err)
	}

	info, err := store.CreateSnapshot(backups)
	if err != nil {
		t.Fatal(err)
	}
	requireBlank(t, store, hash)
	file, err := os.Open(filepath.Join(backups, info.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewReader(compressed)
	for {
		header, err := archive.Next()
		if err != nil {
			t.Fatalf("the erased event is not in the archive: %v", err)
		}
		if filepath.Base(header.Name) != filepath.Base(store.NodePath(hash)) {
			continue
		}
		raw, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sealed_payload") {
			t.Fatal("the archive holds erased contents")
		}
		return
	}
}
