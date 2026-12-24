// Package view keeps the current state of a store in memory so that it can be
// listed, searched, filtered and sorted.
//
// A view holds one Record per entity, built from the business facts in the
// store with the rules in package facts. It follows the store: every read first
// applies whatever was appended, corrected, retracted or erased since the last
// one. The store stays the only source of truth, so a view needs no backup and
// can be opened again at any time.
package view

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kyle-visner/stellarjay"
	"github.com/kyle-visner/stellarjay/facts"
)

// pageSize is how many events are read from the store at a time.
const pageSize = 500

// Record is the current state of one entity. Records are shared between
// readers, so treat everything in one as read-only.
type Record struct {
	EntityID string `json:"entity_id"`
	// Facts holds the fact in force for each predicate.
	Facts map[string]Fact `json:"facts"`
	// UpdatedAt and UpdatedBy describe the newest fact in Facts.
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`

	text string // what Query.Search looks in
}

// Fact is the value in force for one predicate, and where it came from.
type Fact struct {
	// Value is decoded JSON: nil, bool, string, float64, []any or
	// map[string]any. An integer too large for a float64 is a json.Number.
	Value   any       `json:"value"`
	EventID string    `json:"event_id"`
	Actor   string    `json:"actor"`
	At      time.Time `json:"at"`
}

// View is the current state of one store. It is safe for concurrent use.
type View struct {
	store *stellarjay.Store

	mu       sync.RWMutex
	root     string // the last event applied
	next     int    // sequence number of the next event
	entities map[string]*entity
	names    names
}

type entity struct {
	id     string
	events []eventRef
	// linked are other entities that a correction or retraction ties to this
	// one, in either direction. They have to be folded together.
	linked map[*entity]bool
	record *Record // nil when no fact is in force
}

type eventRef struct {
	seq  int
	hash string
}

// Open builds the current state of store. It reads the whole history once.
func Open(store *stellarjay.Store) (*View, error) {
	v := &View{store: store}
	v.reset()
	v.mu.Lock()
	defer v.mu.Unlock()
	return v, v.catchUp()
}

func (v *View) reset() {
	v.root, v.next = "", 0
	v.entities, v.names = map[string]*entity{}, names{}
}

// Get returns the current state of one entity. ok is false when no fact about
// it is in force.
func (v *View) Get(entityID string) (record Record, ok bool, err error) {
	err = v.read(func() error {
		if ent := v.entities[entityID]; ent != nil && ent.record != nil {
			record, ok = *ent.record, true
		}
		return nil
	})
	return record, ok, err
}

// History returns every fact ever recorded about one entity, oldest first, with
// how each one stands now. Erased facts are gone from it.
func (v *View) History(entityID string) ([]facts.Fact, error) {
	history := []facts.Fact{}
	err := v.read(func() error {
		ent := v.entities[entityID]
		if ent == nil {
			return nil
		}
		folded, err := v.fold(connected(ent))
		if err != nil {
			return err
		}
		if found := folded[entityID]; found != nil {
			history = found.History
		}
		return nil
	})
	return history, err
}

// read runs fn on a view that matches the store.
func (v *View) read(fn func() error) error {
	root, err := v.store.CurrentRoot()
	if err != nil {
		return err
	}
	v.mu.RLock()
	if v.root == root {
		defer v.mu.RUnlock()
		return fn()
	}
	v.mu.RUnlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.catchUp(); err != nil {
		return err
	}
	return fn()
}

// catchUp applies the events after v.root. Callers hold mu. After a failure the
// view starts over on the next read, because an event may be half applied.
func (v *View) catchUp() (err error) {
	defer func() {
		if err != nil {
			v.reset()
		}
	}()
	for {
		page, err := v.store.EventPage(v.root, pageSize)
		if err != nil {
			return err
		}
		for _, node := range page.Nodes {
			if err := v.apply(node); err != nil {
				return err
			}
			v.root = node.Hash
			v.next++
		}
		if !page.HasMore {
			return nil
		}
	}
}

func (v *View) apply(node stellarjay.Node) error {
	if node.Erased {
		return nil
	}
	payload, err := v.store.NodePayload(node)
	if err != nil {
		return err
	}
	if node.Type == stellarjay.EraseType {
		return v.applyErasure(payload)
	}
	var p facts.Payload
	if json.Unmarshal(payload, &p) != nil || (p.Predicate == "" && p.Retracts == "") {
		return nil
	}

	ent := v.entities[node.EntityID]
	if ent == nil {
		ent = &entity{id: node.EntityID}
		v.entities[node.EntityID] = ent
	}
	target := v.link(ent, p.Retracts)
	if p.Retracts == "" {
		target = v.link(ent, p.Supersedes)
	}
	ent.events = append(ent.events, eventRef{v.next, node.Hash})

	// A new fact is in force for its predicate whatever came before it. Only a
	// retraction, or a correction that takes a different current fact out of
	// force, can bring an older fact back.
	if p.Retracts != "" || (target != nil && target.holds(p.Supersedes, p.Predicate, ent)) {
		return v.refold(ent)
	}
	current := map[string]Fact{}
	if ent.record != nil {
		for predicate, fact := range ent.record.Facts {
			current[predicate] = fact
		}
	}
	value, err := v.names.decode(p.Value)
	if err != nil {
		return err
	}
	current[v.names.intern(p.Predicate)] = Fact{Value: value, EventID: node.Hash, Actor: v.names.intern(node.Actor), At: node.CreatedAt}
	ent.setFacts(current)
	return nil
}

// link finds the entity that a correction or retraction points at and ties it
// to ent. It returns nil when hash is empty or not a fact in this view.
func (v *View) link(ent *entity, hash string) *entity {
	if hash == "" {
		return nil
	}
	if ent.has(hash) {
		return ent
	}
	for _, other := range v.entities {
		if other != ent && other.has(hash) {
			for _, pair := range [][2]*entity{{ent, other}, {other, ent}} {
				if pair[0].linked == nil {
					pair[0].linked = map[*entity]bool{}
				}
				pair[0].linked[pair[1]] = true
			}
			return other
		}
	}
	return nil
}

func (e *entity) has(hash string) bool {
	for _, event := range e.events {
		if event.hash == hash {
			return true
		}
	}
	return false
}

// holds reports whether hash is current in e and is not simply replaced by a
// new fact for predicate in ent.
func (e *entity) holds(hash, predicate string, ent *entity) bool {
	if e.record == nil {
		return false
	}
	for name, fact := range e.record.Facts {
		if fact.EventID == hash {
			return e != ent || name != predicate
		}
	}
	return false
}

// applyErasure drops events whose contents were permanently erased.
func (v *View) applyErasure(payload []byte) error {
	var record struct {
		Erased []string `json:"erased_event_ids"`
	}
	if err := json.Unmarshal(payload, &record); err != nil {
		return err
	}
	// Object keys are stored contents too, so start the shared copies over.
	v.names = names{}
	gone := make(map[string]bool, len(record.Erased))
	for _, hash := range record.Erased {
		gone[hash] = true
	}
	touched := map[*entity]bool{}
	for _, ent := range v.entities {
		kept := make([]eventRef, 0, len(ent.events))
		for _, event := range ent.events {
			if !gone[event.hash] {
				kept = append(kept, event)
			}
		}
		if len(kept) < len(ent.events) {
			ent.events = kept
			touched[ent] = true
		}
	}
	done := map[*entity]bool{}
	for ent := range touched {
		if done[ent] {
			continue
		}
		if err := v.refold(ent); err != nil {
			return err
		}
		for _, other := range connected(ent) {
			done[other] = true
		}
	}
	for ent := range touched {
		if len(ent.events) == 0 {
			for other := range ent.linked {
				delete(other.linked, ent)
			}
			delete(v.entities, ent.id)
		}
	}
	return nil
}

// connected returns ent and every entity tied to it, directly or through others.
func connected(ent *entity) []*entity {
	seen := map[*entity]bool{ent: true}
	found := []*entity{ent}
	for i := 0; i < len(found); i++ {
		for other := range found[i].linked {
			if !seen[other] {
				seen[other] = true
				found = append(found, other)
			}
		}
	}
	return found
}

// refold works out ent, and everything tied to it, again from the store.
func (v *View) refold(ent *entity) error {
	group := connected(ent)
	folded, err := v.fold(group)
	if err != nil {
		return err
	}
	for _, member := range group {
		current := map[string]Fact{}
		if state := folded[member.id]; state != nil {
			for _, fact := range state.Current {
				value, err := v.names.decode(fact.Value)
				if err != nil {
					return err
				}
				current[v.names.intern(fact.Predicate)] = Fact{
					Value: value, EventID: fact.Hash, Actor: v.names.intern(fact.Actor), At: fact.CreatedAt,
				}
			}
		}
		member.setFacts(current)
	}
	return nil
}

func (v *View) fold(group []*entity) (map[string]*facts.Entity, error) {
	events, err := v.events(group)
	if err != nil {
		return nil, err
	}
	return facts.Fold(events), nil
}

// events reads every fact event of a group from the store, in chain order.
func (v *View) events(group []*entity) ([]facts.Event, error) {
	type source struct {
		eventRef
		entityID string
	}
	var sources []source
	for _, ent := range group {
		for _, event := range ent.events {
			sources = append(sources, source{event, ent.id})
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].seq < sources[j].seq })
	events := make([]facts.Event, 0, len(sources))
	for _, from := range sources {
		node, payload, err := v.store.Event(from.hash)
		if err != nil {
			return nil, err
		}
		events = append(events, facts.Event{
			Hash: from.hash, EntityID: from.entityID, Actor: node.Actor, CreatedAt: node.CreatedAt, Payload: payload,
		})
	}
	return events, nil
}

func (e *entity) setFacts(current map[string]Fact) {
	if len(current) == 0 {
		e.record = nil
		return
	}
	record := &Record{EntityID: e.id, Facts: current}
	predicates := make([]string, 0, len(current))
	for predicate := range current {
		predicates = append(predicates, predicate)
	}
	sort.Strings(predicates)
	var text strings.Builder
	for i, predicate := range predicates {
		fact := current[predicate]
		if i == 0 || fact.At.After(record.UpdatedAt) {
			record.UpdatedAt, record.UpdatedBy = fact.At, fact.Actor
		}
		addText(&text, fact.Value)
	}
	record.text = text.String()
	e.record = record
}

// addText collects the words and numbers in a value, lower case and one value
// per line. A phone number is added a second time as bare digits.
func addText(text *strings.Builder, value any) {
	switch value := value.(type) {
	case string:
		value = strings.ToLower(strings.Join(strings.Fields(value), " "))
		text.WriteString(value)
		text.WriteByte('\n')
		if digits := phoneDigits(value); digits != "" && digits != value {
			text.WriteString(digits)
			text.WriteByte('\n')
		}
	case float64, json.Number:
		raw, _ := json.Marshal(value)
		text.Write(raw)
		text.WriteByte('\n')
	case []any:
		for _, item := range value {
			addText(text, item)
		}
	case map[string]any:
		for _, key := range sortedKeys(value) {
			addText(text, value[key])
		}
	}
}

// phoneDigits returns the digits of a text that looks like a phone number, and
// "" for anything else.
func phoneDigits(text string) string {
	if strings.Trim(text, "0123456789 ()+-./") != "" {
		return ""
	}
	digits := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, text)
	if len(digits) < 7 {
		return ""
	}
	return digits
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// names keeps one copy of each repeated predicate, object key and actor.
type names map[string]string

func (n names) intern(text string) string {
	if known, ok := n[text]; ok {
		return known
	}
	n[text] = text
	return text
}

// decode turns a stored value into plain Go values.
func (n names) decode(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return n.plain(value), nil
}

func (n names) plain(value any) any {
	switch value := value.(type) {
	case json.Number:
		// Past 2^53 a float64 would round an integer, such as a long ID.
		const exact = 1 << 53
		number, err := value.Float64()
		if err == nil && number > -exact && number < exact {
			return number
		}
	case []any:
		for i := range value {
			value[i] = n.plain(value[i])
		}
	case map[string]any:
		object := make(map[string]any, len(value))
		for key, item := range value {
			object[n.intern(key)] = n.plain(item)
		}
		return object
	}
	return value
}
