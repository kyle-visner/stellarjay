package view

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kyle-visner/stellarjay"
	"github.com/kyle-visner/stellarjay/facts"
)

var staff = stellarjay.Context{Actor: "staff-1", Role: "writer"}

func mustUndo(t *testing.T, v *View, request UndoRequest) UndoResult {
	t.Helper()
	plan, err := v.PlanUndo(request)
	if err != nil {
		t.Fatal(err)
	}
	result, err := v.Undo(staff, request, plan.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.UndoPlan, plan) || len(result.Retractions) != len(plan.Reverse) {
		t.Fatalf("the undo did not do what its plan showed\n got %+v\nplan %+v", result, plan)
	}
	return result
}

func wantCode(t *testing.T, err error, code stellarjay.ErrorCode) {
	t.Helper()
	var refused *stellarjay.AppError
	if !errors.As(err, &refused) || refused.Code != code {
		t.Fatalf("error %v, want %s", err, code)
	}
}

// inForce maps each entity and predicate to the event that is current.
func inForce(t *testing.T, v *View) map[string]string {
	t.Helper()
	page, err := v.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, record := range page.Records {
		for predicate, fact := range record.Facts {
			found[record.EntityID+" "+predicate] = fact.EventID
		}
	}
	return found
}

func TestUndoOneChangeAndTakeItBack(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	old := assert(t, store, "p", "phone", "old")
	fresh := assert(t, store, "p", "phone", "new")
	assert(t, store, "p", "email", "a@example.com")

	plan, err := v.PlanUndo(UndoRequest{EventIDs: []string{fresh}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Predicate != "phone" || plan.Changes[0].Before.Hash != fresh || plan.Changes[0].After.Hash != old {
		t.Fatalf("changes %+v", plan.Changes)
	}
	if got := value(t, v, "p", "phone"); got != "new" {
		t.Fatalf("a plan changed the store: %v", got)
	}

	done := mustUndo(t, v, UndoRequest{EventIDs: []string{fresh}, Reason: " typo "})
	if got := value(t, v, "p", "phone"); got != "old" {
		t.Fatalf("after the undo: %v", got)
	}
	history, err := v.History("p")
	if err != nil {
		t.Fatal(err)
	}
	last := history[len(history)-1]
	if last.Hash != done.Retractions[0] || last.Actor != "staff-1" || last.Reason != "typo" || last.Status != facts.StatusRetraction {
		t.Fatalf("the undo in history: %+v", last)
	}

	// A second click finds it done, even with the plan of the first.
	again, err := v.Undo(staff, UndoRequest{EventIDs: []string{fresh}}, plan.PlanID)
	if err != nil || len(again.Retractions) != 0 || len(again.Skipped) != 1 || again.Skipped[0].Reason != SkipReversed || again.Skipped[0].ReversedBy != done.Retractions[0] {
		t.Fatalf("second undo %+v, %v", again, err)
	}
	mustUndo(t, v, UndoRequest{EventIDs: done.Retractions})
	if got := value(t, v, "p", "phone"); got != "new" {
		t.Fatalf("after undoing the undo: %v", got)
	}
	same(t, store, v)
}

func TestUndoOfAReplacedFactChangesNothingCurrent(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	middle := assert(t, store, "p", "phone", "middle")
	assert(t, store, "p", "phone", "latest")
	done := mustUndo(t, v, UndoRequest{EventIDs: []string{middle}})
	if len(done.Reverse) != 1 || len(done.Changes) != 0 || value(t, v, "p", "phone") != "latest" {
		t.Fatalf("%+v", done)
	}
}

func TestUndoSelectsByAuthorEntityAndTime(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	minute := 0
	store.SetClock(func() time.Time { return start.Add(time.Duration(minute) * time.Minute) })
	hashes := map[string]string{}
	for i, change := range []struct{ actor, entity string }{{"bot", "a"}, {"bot", "a"}, {"ann", "a"}, {"bot", "b"}, {"bot", "a"}} {
		minute = i
		hash, err := store.Append(stellarjay.Context{Actor: change.actor}, stellarjay.AppendOptions{
			Type: facts.EventType, EntityID: change.entity, Payload: map[string]any{"predicate": fmt.Sprint("p", i), "value": i},
		})
		if err != nil {
			t.Fatal(err)
		}
		hashes[hash] = fmt.Sprint(i)
	}
	at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Minute) }
	byIndex := func(i int) string {
		for hash, index := range hashes {
			if index == fmt.Sprint(i) {
				return hash
			}
		}
		return ""
	}
	for name, tc := range map[string]struct {
		request UndoRequest
		want    string
	}{
		"window, both ends":  {UndoRequest{Since: at(1), Until: at(3)}, "321"},
		"author":             {UndoRequest{Since: at(0), Actor: "bot"}, "4310"},
		"author and entity":  {UndoRequest{Since: at(1), Actor: "bot", EntityID: "a"}, "41"},
		"after an event":     {UndoRequest{After: byIndex(2)}, "43"},
		"after the last one": {UndoRequest{After: byIndex(4)}, ""},
		"ids and author":     {UndoRequest{EventIDs: []string{byIndex(0), byIndex(2)}, Actor: "ann"}, "2"},
	} {
		plan, err := v.PlanUndo(tc.request)
		if err != nil {
			t.Fatal(name, err)
		}
		got := ""
		for _, fact := range plan.Reverse {
			got += hashes[fact.Hash]
		}
		if got != tc.want {
			t.Errorf("%s: reverses %q, want %q", name, got, tc.want)
		}
	}
}

func TestUndoSkipsErasedAndOtherEvents(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	first := assert(t, store, "p", "name", "Ada")
	private := assert(t, store, "p", "note", "private")
	other, err := store.Append(staff, stellarjay.AppendOptions{Type: "app.log", EntityID: "p", Payload: map[string]any{"note": 1}})
	if err != nil {
		t.Fatal(err)
	}
	erase(t, store, stellarjay.EraseRequest{EventIDs: []string{private}})
	plan, err := v.PlanUndo(UndoRequest{After: first})
	if err != nil {
		t.Fatal(err)
	}
	want := []UndoSkip{{EventID: other, EntityID: "p", Reason: SkipNotFact}, {EventID: private, EntityID: "p", Reason: SkipErased}}
	if len(plan.Reverse) != 0 || !reflect.DeepEqual(plan.Skipped, want) {
		t.Fatalf("%+v", plan)
	}
}

func TestUndoRefusals(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	missing := "sha256:" + fmt.Sprintf("%064d", 1)
	_, err := v.PlanUndo(UndoRequest{EventIDs: []string{missing}})
	wantCode(t, err, stellarjay.ErrNotFound)
	hash := assert(t, store, "p", "phone", "one")
	_, err = v.PlanUndo(UndoRequest{EventIDs: []string{hash, missing}})
	wantCode(t, err, stellarjay.ErrNotFound)
	_, err = v.PlanUndo(UndoRequest{After: missing})
	wantCode(t, err, stellarjay.ErrNotFound)
	// Without a start, an author alone would select all they ever did.
	_, err = v.PlanUndo(UndoRequest{Actor: "sync"})
	wantCode(t, err, stellarjay.ErrValidation)

	// A write elsewhere leaves a plan valid. One that alters its effect does not.
	request := UndoRequest{EventIDs: []string{hash}}
	plan, err := v.PlanUndo(request)
	if err != nil {
		t.Fatal(err)
	}
	assert(t, store, "q", "phone", "elsewhere")
	if again, err := v.PlanUndo(request); err != nil || again.PlanID != plan.PlanID {
		t.Fatalf("plan changed: %v, %v", again, err)
	}
	assert(t, store, "p", "phone", "two")
	_, err = v.Undo(staff, request, plan.PlanID)
	wantCode(t, err, stellarjay.ErrConflict)
	if got := value(t, v, "p", "phone"); got != "two" {
		t.Fatalf("a refused undo wrote: %v", got)
	}
}

func TestUndoWhileOthersWrite(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	var hashes []string
	for i := range 20 {
		hashes = append(hashes, assert(t, store, fmt.Sprint("e", i), "p", i))
	}
	var group sync.WaitGroup
	group.Add(1)
	go func() {
		defer group.Done()
		for i := range 100 {
			if _, err := store.Append(staff, stellarjay.AppendOptions{Type: facts.EventType, EntityID: "busy", Payload: facts.Payload{Predicate: "n", Value: []byte(fmt.Sprint(i))}}); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, hash := range hashes {
		mustUndo(t, v, UndoRequest{EventIDs: []string{hash}})
	}
	group.Wait()
	if got := ids(t, v, Query{}); got != "busy" {
		t.Fatalf("still listed: %s", got)
	}
	same(t, store, v)
}

// On random histories that cross entities, undoing everything after a point
// brings back exactly what was current then, a plan's changes are the changes
// that happen, and undoing an undo cancels it.
func TestUndoOnRandomHistories(t *testing.T) {
	for seed := int64(0); seed < 10; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewSource(seed))
			store := newStore(t)
			v := open(t, store)
			var hashes []string
			grow := func(steps int) {
				for range steps {
					payload := map[string]any{"predicate": fmt.Sprint("p", random.Intn(2)), "value": len(hashes)}
					if len(hashes) > 0 {
						target := hashes[random.Intn(len(hashes))]
						switch random.Intn(8) {
						case 0, 1:
							payload["supersedes"] = target
						case 2, 3, 4:
							payload = map[string]any{"retracts": target}
						}
					}
					hashes = append(hashes, write(t, store, fmt.Sprint("e", random.Intn(4)), payload))
				}
			}
			grow(20)
			checkpoint, saved := hashes[len(hashes)-1], inForce(t, v)
			grow(25)

			for range 5 {
				before := inForce(t, v)
				done := mustUndo(t, v, UndoRequest{EventIDs: []string{hashes[random.Intn(len(hashes))], hashes[random.Intn(len(hashes))]}})
				after := inForce(t, v)
				predicted := map[string]string{}
				for name, hash := range before {
					predicted[name] = hash
				}
				for _, change := range done.Changes {
					delete(predicted, change.EntityID+" "+change.Predicate)
					if change.After != nil {
						predicted[change.EntityID+" "+change.Predicate] = change.After.Hash
					}
				}
				if !reflect.DeepEqual(after, predicted) {
					t.Fatalf("after the undo %v\nplan predicted %v", after, predicted)
				}
				if len(done.Retractions) == 0 {
					continue
				}
				if random.Intn(2) == 0 {
					mustUndo(t, v, UndoRequest{EventIDs: done.Retractions})
					if got := inForce(t, v); !reflect.DeepEqual(got, before) {
						t.Fatalf("undoing the undo gave %v\nwant %v", got, before)
					}
				}
			}
			mustUndo(t, v, UndoRequest{After: checkpoint})
			if got := inForce(t, v); !reflect.DeepEqual(got, saved) {
				t.Fatalf("restored %v\nwant %v", got, saved)
			}
			same(t, store, v)
		})
	}
}
