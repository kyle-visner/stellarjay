package view

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kyle-visner/stellarjay"
	"github.com/kyle-visner/stellarjay/facts"
)

// UndoRequest selects the changes to undo. An event is selected when it matches
// every field that is set, and at least one of EventIDs, Since and After must
// be set.
type UndoRequest struct {
	// EventIDs names single changes, such as one line of History.
	EventIDs []string
	// Actor and EntityID keep only the changes by one author or to one entity.
	Actor    string
	EntityID string
	// Since and Until bound the time of the change. Both are inclusive.
	Since time.Time
	Until time.Time
	// After selects the changes that follow this event. With the root of a
	// checkpoint and nothing else, the undo restores that checkpoint.
	After string
	// Reason is recorded on every reversal.
	Reason string
}

// UndoPlan is what an undo does.
type UndoPlan struct {
	// PlanID names exactly these reversals and their effect.
	PlanID string `json:"plan_id"`
	// Reverse lists the facts and retractions to take back, newest first.
	Reverse []facts.Fact `json:"reverse"`
	// Changes lists what is different afterwards. A reversed fact that was no
	// longer current is not in it, because undoing it changes no current value.
	Changes []UndoChange `json:"changes"`
	// Skipped lists selected events that the undo leaves alone.
	Skipped []UndoSkip `json:"skipped"`
}

// UndoChange is one predicate whose current fact an undo changes. Before or
// After is nil when no fact is in force.
type UndoChange struct {
	EntityID  string      `json:"entity_id"`
	Predicate string      `json:"predicate"`
	Before    *facts.Fact `json:"before"`
	After     *facts.Fact `json:"after"`
}

// Reasons an event is in UndoPlan.Skipped.
const (
	SkipReversed = "already_reversed"
	SkipErased   = "erased"
	SkipNotFact  = "not_a_fact"
)

// UndoSkip is a selected event that an undo leaves alone.
type UndoSkip struct {
	EventID  string `json:"event_id"`
	EntityID string `json:"entity_id"`
	Reason   string `json:"reason"`
	// ReversedBy is the retraction in force, for SkipReversed.
	ReversedBy string `json:"reversed_by,omitempty"`
}

// UndoResult is a finished undo.
type UndoResult struct {
	UndoPlan
	// Retractions are the events written, in the order of Reverse. Undo them to
	// take the undo back.
	Retractions []string `json:"retractions"`
}

// PlanUndo shows what an undo would do and writes nothing.
func (v *View) PlanUndo(request UndoRequest) (UndoPlan, error) {
	plan, _, err := v.planUndo(request)
	return plan, err
}

// Undo takes back the selected changes in one write, all or none. Nothing is
// removed from history: each reversal is a new retraction by ctx.Actor, so an
// undo can be undone too.
//
// Pass the PlanID of a plan a person has seen, and Undo refuses with a conflict
// when it would no longer do exactly that. An empty planID skips the check. When
// everything selected is already undone, nothing is written.
func (v *View) Undo(ctx stellarjay.Context, request UndoRequest, planID string) (UndoResult, error) {
	for {
		plan, root, err := v.planUndo(request)
		if err != nil {
			return UndoResult{}, err
		}
		result := UndoResult{UndoPlan: plan, Retractions: []string{}}
		if len(plan.Reverse) == 0 {
			return result, nil
		}
		if planID != "" && planID != plan.PlanID {
			return UndoResult{}, &stellarjay.AppError{Code: stellarjay.ErrConflict, Message: "the undo is no longer what the plan showed; plan it again"}
		}
		batch := make([]stellarjay.AppendOptions, len(plan.Reverse))
		for i, fact := range plan.Reverse {
			batch[i] = stellarjay.AppendOptions{
				Type: facts.EventType, EntityID: fact.EntityID, Command: facts.CommandRetract,
				Payload: facts.Payload{Retracts: fact.Hash, Reason: strings.TrimSpace(request.Reason)},
			}
		}
		result.Retractions, err = v.store.AppendBatchAt(ctx, batch, root)
		if err == nil {
			return result, nil
		}
		// Another write came first. Plan again on top of it.
		var refused *stellarjay.AppError
		if !errors.As(err, &refused) || refused.Code != stellarjay.ErrConflict {
			return UndoResult{}, err
		}
	}
}

// planUndo also returns the root the plan was made against.
func (v *View) planUndo(request UndoRequest) (plan UndoPlan, root string, err error) {
	if len(request.EventIDs) == 0 && request.Since.IsZero() && request.After == "" {
		return UndoPlan{}, "", &stellarjay.AppError{Code: stellarjay.ErrValidation, Message: "an undo needs event IDs, a start time or an event to start after"}
	}
	err = v.read(func() error {
		root = v.root
		nodes, err := v.selectNodes(request)
		if err != nil {
			return err
		}
		plan, err = v.planReversals(nodes)
		return err
	})
	return plan, root, err
}

// selectNodes returns the selected events in chain order.
func (v *View) selectNodes(request UndoRequest) ([]stellarjay.Node, error) {
	wanted := make(map[string]bool, len(request.EventIDs))
	for _, id := range request.EventIDs {
		known := false
		if v.root != "" {
			var err error
			if known, err = v.store.ContainsRoot(id); err != nil {
				return nil, err
			}
		}
		if !known {
			return nil, &stellarjay.AppError{Code: stellarjay.ErrNotFound, Message: "event " + id + " is not in this store"}
		}
		wanted[id] = true
	}
	var selected []stellarjay.Node
	if v.root == "" {
		return selected, nil
	}
	after := request.After
	for {
		page, err := v.store.MetadataEventPageAt(after, v.root, pageSize)
		if err != nil {
			return nil, err
		}
		for _, node := range page.Nodes {
			after = node.Hash
			if (len(wanted) == 0 || wanted[node.Hash]) &&
				(request.Actor == "" || node.Actor == request.Actor) &&
				(request.EntityID == "" || node.EntityID == request.EntityID) &&
				(request.Since.IsZero() || !node.CreatedAt.Before(request.Since)) &&
				(request.Until.IsZero() || !node.CreatedAt.After(request.Until)) &&
				node.Type != stellarjay.EraseType {
				selected = append(selected, node)
			}
		}
		if !page.HasMore {
			return selected, nil
		}
	}
}

func (v *View) planReversals(nodes []stellarjay.Node) (UndoPlan, error) {
	plan := UndoPlan{Reverse: []facts.Fact{}, Changes: []UndoChange{}, Skipped: []UndoSkip{}}
	selected := make(map[string]bool, len(nodes))
	group, grouped := []*entity{}, map[*entity]bool{}
	for _, node := range nodes {
		selected[node.Hash] = true
		ent := v.entities[node.EntityID]
		if ent == nil || grouped[ent] {
			continue
		}
		for _, member := range connected(ent) {
			grouped[member] = true
			group = append(group, member)
		}
	}
	events, err := v.events(group)
	if err != nil {
		return UndoPlan{}, err
	}
	reverse, already := facts.Reversals(events, selected)

	before := facts.Fold(events)
	known := map[string]facts.Fact{}
	for _, state := range before {
		for _, fact := range state.History {
			known[fact.Hash] = fact
		}
	}
	for _, hash := range reverse {
		fact := known[hash]
		plan.Reverse = append(plan.Reverse, fact)
		payload, err := json.Marshal(facts.Payload{Retracts: hash})
		if err != nil {
			return UndoPlan{}, err
		}
		events = append(events, facts.Event{Hash: "undo of " + hash, EntityID: fact.EntityID, Payload: payload})
	}
	plan.Changes = changes(before, facts.Fold(events))

	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		skip := UndoSkip{EventID: node.Hash, EntityID: node.EntityID}
		_, isFact := known[node.Hash]
		switch {
		case node.Erased:
			skip.Reason = SkipErased
		case !isFact:
			skip.Reason = SkipNotFact
		case already[node.Hash] != "":
			skip.Reason, skip.ReversedBy = SkipReversed, already[node.Hash]
		default:
			continue
		}
		plan.Skipped = append(plan.Skipped, skip)
	}
	plan.PlanID = planID(plan)
	return plan, nil
}

// changes compares the current facts before and after, by entity and predicate.
func changes(before, after map[string]*facts.Entity) []UndoChange {
	type key struct{ entityID, predicate string }
	found := map[key]*UndoChange{}
	at := func(fact facts.Fact) *UndoChange {
		k := key{fact.EntityID, fact.Predicate}
		if found[k] == nil {
			found[k] = &UndoChange{EntityID: fact.EntityID, Predicate: fact.Predicate}
		}
		return found[k]
	}
	for _, state := range before {
		for _, fact := range state.Current {
			at(fact).Before = &fact
		}
	}
	for _, state := range after {
		for _, fact := range state.Current {
			at(fact).After = &fact
		}
	}
	list := []UndoChange{}
	for _, change := range found {
		if change.Before == nil || change.After == nil || change.Before.Hash != change.After.Hash {
			list = append(list, *change)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].EntityID != list[j].EntityID {
			return list[i].EntityID < list[j].EntityID
		}
		return list[i].Predicate < list[j].Predicate
	})
	return list
}

func planID(plan UndoPlan) string {
	hash := func(fact *facts.Fact) string {
		if fact == nil {
			return "none"
		}
		return fact.Hash
	}
	sum := sha256.New()
	for _, fact := range plan.Reverse {
		fmt.Fprintf(sum, "reverse %s\n", fact.Hash)
	}
	for _, change := range plan.Changes {
		fmt.Fprintf(sum, "change %s %s\n", hash(change.Before), hash(change.After))
	}
	return "plan:" + hex.EncodeToString(sum.Sum(nil))[:16]
}
