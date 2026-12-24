package stellarjay_test

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	stellarjay "github.com/kyle-visner/stellarjay"
	"github.com/kyle-visner/stellarjay/facts"
)

func migrationKey(letter string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(letter, 32)))
}

func TestMigrateDataKeyKeepsCorrectionsAndUndos(t *testing.T) {
	source, err := stellarjay.OpenStoreWithDataKey(t.TempDir(), migrationKey("o"))
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	add := func(entity, payload string) string {
		t.Helper()
		hash, err := source.Append(stellarjay.Context{Actor: "staff-1", Role: "writer"}, stellarjay.AppendOptions{
			Type: facts.EventType, EntityID: entity, Command: "fact", Payload: json.RawMessage(payload),
		})
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	// phone: a change that was undone.
	add("m1", `{"predicate":"phone","value":"old"}`)
	changed := add("m1", `{"predicate":"phone","value":"new"}`)
	add("m1", `{"retracts":"`+changed+`","reason":"undo"}`)
	// level: an undo that was itself undone.
	add("m1", `{"predicate":"level","value":"silver"}`)
	gold := add("m1", `{"predicate":"level","value":"gold"}`)
	undo := add("m1", `{"retracts":"`+gold+`"}`)
	add("m1", `{"retracts":"`+undo+`"}`)
	// city: a correction filed under another predicate, so only the reference
	// takes the wrong fact out of force.
	wrong := add("m1", `{"predicate":"town","value":"Kent"}`)
	add("m1", `{"predicate":"city","value":"Seattle","supersedes":"`+wrong+`"}`)
	// m2: an undone change whose contents were then erased.
	add("m2", `{"predicate":"phone","value":"kept"}`)
	private := add("m2", `{"predicate":"phone","value":"private"}`)
	add("m2", `{"retracts":"`+private+`"}`)
	erase := stellarjay.EraseRequest{EventIDs: []string{private}}
	plan, err := source.PlanErase(erase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Erase(stellarjay.Context{Actor: "staff-1", Role: "eraser"}, erase, plan.PlanID); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "migrated")
	info, err := source.MigrateDataKey(dir, migrationKey("n"))
	if err != nil {
		t.Fatal(err)
	}
	destination, err := stellarjay.OpenStoreWithDataKey(dir, migrationKey("n"))
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	if _, _, err := destination.VerifyAll(); err != nil {
		t.Fatal(err)
	}

	before, after := foldStore(t, source), foldStore(t, destination)
	for _, id := range []string{"m1", "m2"} {
		if len(before[id].History) != len(after[id].History) {
			t.Fatalf("%s: history %d, want %d", id, len(after[id].History), len(before[id].History))
		}
		for i, want := range before[id].History {
			got := after[id].History[i]
			if got.Status != want.Status || string(got.Value) != string(want.Value) || got.Hash != info.HashMap[want.Hash] ||
				got.Retracts != info.HashMap[want.Retracts] || got.Supersedes != info.HashMap[want.Supersedes] {
				t.Errorf("%s fact %d after migration = %+v, before = %+v", id, i, got, want)
			}
		}
	}
	if got := currentValues(after["m1"]); got != `city="Seattle" level="gold" phone="old"` {
		t.Errorf("m1 current = %s", got)
	}
	if got := currentValues(after["m2"]); got != `phone="kept"` {
		t.Errorf("m2 current = %s", got)
	}
}

func foldStore(t *testing.T, store *stellarjay.Store) map[string]*facts.Entity {
	t.Helper()
	nodes, err := store.AuditLog()
	if err != nil {
		t.Fatal(err)
	}
	var events []facts.Event
	for _, node := range nodes {
		payload, err := store.NodePayload(node)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, facts.Event{Hash: node.Hash, EntityID: node.EntityID, Actor: node.Actor, CreatedAt: node.CreatedAt, Payload: payload})
	}
	return facts.Fold(events)
}

func currentValues(entity *facts.Entity) string {
	var parts []string
	for _, f := range entity.Current {
		parts = append(parts, f.Predicate+"="+string(f.Value))
	}
	return strings.Join(parts, " ")
}
