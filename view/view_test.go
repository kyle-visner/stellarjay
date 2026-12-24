package view

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kyle-visner/stellarjay"
	"github.com/kyle-visner/stellarjay/facts"
)

func newStore(t testing.TB) *stellarjay.Store {
	t.Helper()
	store, err := stellarjay.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func open(t testing.TB, store *stellarjay.Store) *View {
	t.Helper()
	v, err := Open(store)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func write(t testing.TB, store *stellarjay.Store, entity string, payload map[string]any) string {
	t.Helper()
	hash, err := store.Append(stellarjay.Context{Actor: "sync", Role: "writer"}, stellarjay.AppendOptions{
		Type: facts.EventType, EntityID: entity, Command: facts.CommandAssert, Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func assert(t testing.TB, store *stellarjay.Store, entity, predicate string, value any) string {
	t.Helper()
	return write(t, store, entity, map[string]any{"predicate": predicate, "value": value})
}

func erase(t testing.TB, store *stellarjay.Store, request stellarjay.EraseRequest) {
	t.Helper()
	plan, err := store.PlanErase(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Erase(stellarjay.Context{Actor: "eraser"}, request, plan.PlanID); err != nil {
		t.Fatal(err)
	}
}

func ids(t testing.TB, v *View, q Query) string {
	t.Helper()
	result, err := v.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, record := range result.Records {
		out = append(out, record.EntityID)
	}
	return strings.Join(out, " ")
}

func value(t testing.TB, v *View, entity, field string) any {
	t.Helper()
	record, _, err := v.Get(entity)
	if err != nil {
		t.Fatal(err)
	}
	return record.Field(field)
}

func members(t testing.TB) (*stellarjay.Store, *View) {
	store := newStore(t)
	v := open(t, store)
	assert(t, store, "business:1", "details", map[string]any{"name": "Alder Street Books", "phone": "(206) 555-0114", "seen": "2026-12-23T10:00:00Z"})
	assert(t, store, "business:1", "membership", map[string]any{"status": "Active", "level": "Basic", "joined": "2019-03-02"})
	assert(t, store, "business:1", "balance", 0)
	assert(t, store, "business:2", "details", map[string]any{"name": "bayline dental", "phone": "206.555.0188"})
	assert(t, store, "business:2", "membership", map[string]any{"status": "active", "level": "Plus", "joined": "2021-09-14"})
	assert(t, store, "business:2", "balance", 450)
	assert(t, store, "business:2", "groups", []any{"Ambassadors", "Health"})
	assert(t, store, "business:3", "details", map[string]any{"name": "Cedar Harbor Coffee"})
	assert(t, store, "business:3", "membership", map[string]any{"status": "Dropped", "level": nil})
	assert(t, store, "person:9", "details", map[string]any{"name": "Priya of Alder Street"})
	return store, v
}

func TestQuery(t *testing.T) {
	_, v := members(t)
	name, balance := []Order{{Field: "details.name"}}, []Order{{Field: "balance", Desc: true}}
	where := func(field string, op Op, value any) []Filter { return []Filter{{field, op, value}} }
	for title, test := range map[string]struct {
		query Query
		want  string
	}{
		"everything":              {Query{}, "business:1 business:2 business:3 person:9"},
		"prefix and name":         {Query{EntityPrefix: "business:", Sort: name}, "business:1 business:2 business:3"},
		"missing last, desc":      {Query{EntityPrefix: "business:", Sort: balance}, "business:2 business:1 business:3"},
		"missing last, asc":       {Query{EntityPrefix: "business:", Sort: []Order{{Field: "balance"}}}, "business:1 business:2 business:3"},
		"all words, any order":    {Query{Search: "street ALDER"}, "business:1 person:9"},
		"phone, other format":     {Query{Search: "206-555-0188"}, "business:2"},
		"phone, part":             {Query{Search: "555 0114"}, "business:1"},
		"date inside a time":      {Query{Search: "2026-12-23"}, "business:1"},
		"keys are not searched":   {Query{Search: "membership"}, ""},
		"is ignores case":         {Query{Where: where("membership.status", Is, "Active")}, "business:1 business:2"},
		"is not passes missing":   {Query{Where: where("membership.status", IsNot, "active")}, "business:3 person:9"},
		"more":                    {Query{Where: where("balance", More, 0)}, "business:2"},
		"at least":                {Query{Where: where("balance", AtLeast, 0)}, "business:1 business:2"},
		"dates":                   {Query{Where: where("membership.joined", Less, "2020-01-01")}, "business:1"},
		"text is not a number":    {Query{Where: where("balance", More, "0")}, ""},
		"in":                      {Query{Where: where("membership.level", In, []string{"Plus", "Gold"})}, "business:2"},
		"list item":               {Query{Where: where("groups", Is, "health")}, "business:2"},
		"no list item":            {Query{EntityPrefix: "business:", Where: where("groups", IsNot, "health")}, "business:1 business:3"},
		"contains":                {Query{Where: where("details.name", Contains, "HARBOR")}, "business:3"},
		"null is missing":         {Query{EntityPrefix: "business:", Where: where("membership.level", Missing, nil)}, "business:3"},
		"exists":                  {Query{Where: where("balance", Exists, nil)}, "business:1 business:2"},
		"key below a plain value": {Query{Where: where("balance.amount", Exists, nil)}, ""},
		"page":                    {Query{Sort: name, Offset: 1, Limit: 2}, "business:2 business:3"},
		"past the end":            {Query{Offset: 9}, ""},
		"filters all apply": {Query{Search: "206", Where: []Filter{
			{"membership.status", Is, "active"}, {"balance", More, 0}}}, "business:2"},
	} {
		if got := ids(t, v, test.query); got != test.want {
			t.Errorf("%s: got %q, want %q", title, got, test.want)
		}
	}
	page, err := v.Query(Query{Limit: 1})
	if err != nil || page.Total != 4 || len(page.Records) != 1 || page.Root == "" {
		t.Fatalf("page %+v, %v", page, err)
	}
}

func TestQueryRefusesMistakes(t *testing.T) {
	v := open(t, newStore(t))
	for _, q := range []Query{
		{Limit: -1}, {Offset: -1}, {Sort: []Order{{}}},
		{Where: []Filter{{"", Is, 1}}}, {Where: []Filter{{"a", "like", 1}}}, {Where: []Filter{{"a", In, "x"}}},
		{Where: []Filter{{"a", Contains, 1}}}, {Where: []Filter{{"a", Is, nil}}}, {Where: []Filter{{"a", Less, []int{1}}}},
		{Where: []Filter{{"a", Is, func() {}}}},
	} {
		if _, err := v.Query(q); err == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	if got := ids(t, v, Query{Search: "x"}); got != "" {
		t.Fatalf("empty store returned %q", got)
	}
}

func TestLongNumbersStayExact(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	assert(t, store, "a", "id", json.Number("9007199254740993"))
	assert(t, store, "b", "id", json.Number("9007199254740992"))
	if got := ids(t, v, Query{Where: []Filter{{"id", Is, json.Number("9007199254740993")}}}); got != "a" {
		t.Fatalf("got %q", got)
	}
}

func TestPredicateWithDots(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	assert(t, store, "a", "contact.main", map[string]any{"name": "Ada"})
	if got := value(t, v, "a", "contact.main.name"); got != "Ada" {
		t.Fatalf("got %v", got)
	}
}

func TestFollowsCorrectionsAndUndo(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	old := assert(t, store, "p", "phone", "old")
	fresh := write(t, store, "p", map[string]any{"predicate": "phone", "value": "new", "supersedes": old})
	if got := value(t, v, "p", "phone"); got != "new" {
		t.Fatalf("after correcting: %v", got)
	}
	undo := write(t, store, "p", map[string]any{"retracts": fresh})
	if got := value(t, v, "p", "phone"); got != "old" {
		t.Fatalf("after undoing: %v", got)
	}
	write(t, store, "p", map[string]any{"retracts": undo})
	if got := value(t, v, "p", "phone"); got != "new" {
		t.Fatalf("after undoing the undo: %v", got)
	}
	history, err := v.History("p")
	if err != nil || len(history) != 4 || history[0].Status != facts.StatusSuperseded || history[1].Status != facts.StatusCurrent {
		t.Fatalf("history %+v, %v", history, err)
	}
	write(t, store, "p", map[string]any{"retracts": old})
	write(t, store, "p", map[string]any{"retracts": fresh})
	if _, ok, _ := v.Get("p"); ok {
		t.Fatal("an entity with nothing in force is still listed")
	}
}

func TestErasedContentsLeaveTheView(t *testing.T) {
	store, v := members(t)
	records, err := v.Query(Query{})
	if err != nil || records.Total != 4 {
		t.Fatal(err)
	}
	erase(t, store, stellarjay.EraseRequest{EntityIDs: []string{"person:9"}, ScrubMetadata: true})
	single := assert(t, store, "business:3", "note", map[string]any{"privatekey": "secret note"})
	if got := ids(t, v, Query{Search: "secret"}); got != "business:3" {
		t.Fatalf("got %q", got)
	}
	erase(t, store, stellarjay.EraseRequest{EventIDs: []string{single}})
	for _, search := range []string{"priya", "secret"} {
		if got := ids(t, v, Query{Search: search}); got != "" {
			t.Fatalf("%s: got %q", search, got)
		}
	}
	if history, err := v.History("person:9"); err != nil || len(history) != 0 {
		t.Fatalf("history %+v, %v", history, err)
	}
	if v.entities["person:9"] != nil || v.names["privatekey"] != "" {
		t.Fatal("erased contents are still in memory")
	}
	same(t, store, v)
}

// same checks a view that followed the store against a new one and against a
// fold of the whole history.
func same(t *testing.T, store *stellarjay.Store, followed *View) {
	t.Helper()
	got, err := followed.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := open(t, store).Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("followed view differs from a new one\n got %+v\nwant %+v", got, want)
	}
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
	expected := map[string]string{}
	for id, ent := range facts.Fold(events) {
		for _, fact := range ent.Current {
			expected[id+" "+fact.Predicate] = fact.Hash
		}
	}
	actual := map[string]string{}
	for _, record := range got.Records {
		for predicate, fact := range record.Facts {
			actual[record.EntityID+" "+predicate] = fact.EventID
		}
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("view differs from the fold\n got %v\nwant %v", actual, expected)
	}
}

// Random histories, with corrections and retractions that cross entities and
// erasures in between, must always match the rules in package facts.
func TestMatchesFoldOnRandomHistories(t *testing.T) {
	for seed := int64(0); seed < 24; seed++ {
		seed := seed
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewSource(seed))
			store := newStore(t)
			v := open(t, store)
			var hashes []string
			for step := 0; step < 60; step++ {
				entity, predicate := fmt.Sprint("e", random.Intn(4)), fmt.Sprint("p", random.Intn(2))
				payload := map[string]any{"predicate": predicate, "value": step}
				if len(hashes) > 0 {
					target := hashes[random.Intn(len(hashes))]
					switch random.Intn(10) {
					case 0, 1, 2:
						payload["supersedes"] = target
					case 3, 4, 5:
						payload = map[string]any{"retracts": target}
					case 6:
						request := stellarjay.EraseRequest{EventIDs: []string{target}}
						if plan, err := store.PlanErase(request); err == nil {
							if _, err := store.Erase(stellarjay.Context{Actor: "eraser"}, request, plan.PlanID); err != nil {
								t.Fatal(err)
							}
						}
						continue
					}
				}
				hashes = append(hashes, write(t, store, entity, payload))
				if random.Intn(12) == 0 {
					same(t, store, v)
				}
			}
			same(t, store, v)
		})
	}
}

func TestReadsWhileWriting(t *testing.T) {
	store := newStore(t)
	v := open(t, store)
	var group sync.WaitGroup
	for reader := 0; reader < 4; reader++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for i := 0; i < 50; i++ {
				if _, err := v.Query(Query{Search: "x", Sort: []Order{{Field: "n"}}}); err != nil {
					t.Error(err)
				}
				if _, err := v.History("e1"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for i := 0; i < 100; i++ {
		hash := assert(t, store, fmt.Sprint("e", i%5), "n", i)
		if i%10 == 0 {
			erase(t, store, stellarjay.EraseRequest{EventIDs: []string{hash}})
		}
	}
	group.Wait()
	same(t, store, v)
}

func TestViewFollowsABatch(t *testing.T) {
	store := newStore(t)
	assert(t, store, "business:1", "name", "Old name")
	v := open(t, store)
	root, err := store.CurrentRoot()
	if err != nil {
		t.Fatal(err)
	}
	var batch []stellarjay.AppendOptions
	for i := 1; i <= 3; i++ {
		batch = append(batch, stellarjay.AppendOptions{
			Type: facts.EventType, EntityID: fmt.Sprintf("business:%d", i), Command: facts.CommandAssert,
			Payload: map[string]any{"predicate": "name", "value": fmt.Sprintf("Harbor %d", i)},
		})
	}
	if _, err := store.AppendBatchAt(stellarjay.Context{Actor: "sync"}, batch, root); err != nil {
		t.Fatal(err)
	}
	page, err := v.Query(Query{Search: "harbor"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 3 {
		t.Fatalf("records after the batch = %+v", page.Records)
	}
}
