package stellarjay

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/kyle-visner/stellarjay/facts"
)

const (
	// EraseType is the type of the events that record an erasure or reopen an
	// erased entity.
	EraseType = "stellarjay.erase"
	// EraserRole is the role recorded on every erase event.
	EraserRole = "eraser"

	reservedTypePrefix = "stellarjay."
	eraseCommand       = "erase"
	reopenCommand      = "reopen"
	// maxErasePerRecord keeps one record's payload well under the API's
	// response limit.
	maxErasePerRecord  = 1000
	maxMentions        = 500
	maxMentionTexts    = 20
	minMentionLength   = 3
	maxReferenceLength = 200
	erasureListFormat  = 1
)

// erasedPayload is what readers get in place of an erased payload.
var erasedPayload = []byte("null")

// EraseRequest selects what to erase permanently.
type EraseRequest struct {
	// EntityIDs erases every event of each entity and closes the entity, so
	// later writes to it are refused until ReopenEntity.
	EntityIDs []string `json:"entity_ids,omitempty"`
	// EventIDs erases single events. Their entities stay open.
	EventIDs []string `json:"event_ids,omitempty"`
	// Mentions are texts to look for in every other event. Matches are listed
	// in the plan and are never erased by themselves.
	Mentions []string `json:"mentions,omitempty"`
	// ScrubMetadata also blanks the entity ID and command of each event, for
	// stores whose identifiers are themselves personal.
	ScrubMetadata bool `json:"scrub_metadata,omitempty"`
	// Reference identifies the request behind the erasure, such as a ticket
	// number. It is kept in history, so it must not hold personal data.
	Reference string `json:"reference,omitempty"`
}

// Reasons an event is in an ErasePlan.
const (
	// EraseReasonRequested marks an event the request selected.
	EraseReasonRequested = "requested"
	// EraseReasonResurface marks an earlier fact that would become current
	// again if only the requested events were erased.
	EraseReasonResurface = "would_resurface"
)

// EraseTarget is one event an erasure removes. It never holds the payload.
type EraseTarget struct {
	EventID   string    `json:"event_id"`
	Type      string    `json:"type"`
	EntityID  string    `json:"entity_id,omitempty"`
	Actor     string    `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
	Reason    string    `json:"reason"`
}

// EraseMention is an event outside the plan that contains a searched text.
type EraseMention struct {
	EventID  string `json:"event_id"`
	Type     string `json:"type"`
	EntityID string `json:"entity_id,omitempty"`
	// Texts holds the positions in EraseRequest.Mentions that matched.
	Texts []int `json:"texts"`
}

// ErasePlan says exactly what an erasure would do.
type ErasePlan struct {
	PlanID            string         `json:"plan_id"`
	Root              string         `json:"root"`
	Events            []EraseTarget  `json:"events"`
	ClosesEntities    []string       `json:"closes_entities"`
	Mentions          []EraseMention `json:"mentions"`
	MentionsTruncated bool           `json:"mentions_truncated"`
	// StrayFiles counts leftovers of failed writes. They are outside the
	// history but may hold the same data, so every erasure removes them all.
	StrayFiles int `json:"stray_files"`
}

// EraseResult reports a completed erasure.
type EraseResult struct {
	PlanID string `json:"plan_id"`
	Root   string `json:"root"`
	// Records are the hashes of the events that record the erasure.
	Records []string `json:"records"`
	Erased  int      `json:"erased"`
	// Replayed is true when this plan had already been carried out.
	Replayed bool `json:"replayed"`
}

type erasedEvent struct {
	ID string `json:"id"`
	// Digest is the hash of what remains of the event, which verifies it from
	// then on in place of its content address.
	Digest string `json:"digest"`
}

type entityToken struct {
	Salt  string `json:"salt"`
	Token string `json:"token"`
}

// eraseRecord is the sealed payload of an EraseType event.
type eraseRecord struct {
	PlanID    string        `json:"plan_id,omitempty"`
	Last      bool          `json:"last,omitempty"`
	Events    []erasedEvent `json:"events,omitempty"`
	Scrub     bool          `json:"scrub,omitempty"`
	Closed    []entityToken `json:"closed,omitempty"`
	Reopened  []entityToken `json:"reopened,omitempty"`
	Reference string        `json:"reference,omitempty"`
}

// erasure is what the store remembers about one erased event.
type erasure struct {
	// digests are every valid remainder. Scrubbing an event that was already
	// erased adds a second one.
	digests []string
	scrub   bool
}

type erasureList struct {
	Format   int           `json:"format"`
	Events   []string      `json:"events"`
	Scrubbed []string      `json:"scrubbed"`
	Closed   []entityToken `json:"closed"`
}

func isEraseRecord(node Node) bool {
	return node.Type == EraseType && node.Role == EraserRole && node.SealedPayload != nil
}

func hasContents(node Node) bool {
	return node.SealedPayload != nil || len(node.Payload) > 0 || node.RequestHash != ""
}

// remainder is what is left of an event after erasing it.
func remainder(node Node, scrub bool) Node {
	node.SealedPayload, node.Payload, node.RequestHash = nil, nil, ""
	if scrub {
		node.EntityID, node.Command = "", ""
	}
	return node
}

func remainderDigest(node Node) (string, error) {
	raw, err := json.Marshal(node)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (s *Store) erasureOf(hash string) (erasure, bool) {
	s.erasedMu.RLock()
	defer s.erasedMu.RUnlock()
	found, ok := s.erased[hash]
	return found, ok
}

func (s *Store) rememberErasure(id, digest string, scrub bool) {
	s.erasedMu.Lock()
	defer s.erasedMu.Unlock()
	known := s.erased[id]
	for _, existing := range known.digests {
		if existing == digest {
			return
		}
	}
	// A new slice, because readers may hold the old one.
	digests := append(append([]string(nil), known.digests...), digest)
	s.erased[id] = erasure{digests: digests, scrub: known.scrub || scrub}
}

// checkErased verifies an event whose contents are gone. handled is false when
// the event still has its contents or was never erased, so that the normal
// content address check applies.
func (s *Store) checkErased(node Node) (handled bool, err error) {
	known, ok := s.erasureOf(node.Hash)
	if !ok || hasContents(node) {
		return false, nil
	}
	digest, err := remainderDigest(node)
	if err != nil {
		return true, err
	}
	for _, valid := range known.digests {
		if digest == valid {
			return true, nil
		}
	}
	return true, appErr(ErrIntegrity, "erased node %s does not match its erasure record", node.Hash)
}

// blanked reports whether node is already as empty as its erasure requires.
func (known erasure) blanked(node Node) bool {
	return !hasContents(node) && (!known.scrub || (node.EntityID == "" && node.Command == ""))
}

func (s *Store) decodeEraseRecord(node Node) (eraseRecord, error) {
	var record eraseRecord
	raw, err := decryptPayload(s.key, node.SealedPayload)
	if err != nil {
		return record, fmt.Errorf("erasure record %s: %w", node.Hash, err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return record, appErr(ErrIntegrity, "erasure record %s is not valid: %v", node.Hash, err)
	}
	return record, nil
}

// publicErasePayload is the part of a record that readers see: which events are
// gone, so they can drop their own copies.
func publicErasePayload(record eraseRecord) ([]byte, error) {
	ids := make([]string, 0, len(record.Events))
	for _, event := range record.Events {
		ids = append(ids, event.ID)
	}
	return json.Marshal(struct {
		Erased    []string `json:"erased_event_ids"`
		Reference string   `json:"reference,omitempty"`
	}{ids, record.Reference})
}

// learnErasures notes the events a record erased. History is walked newest to
// oldest, so a record is always learned before the events it covers are read.
func (s *Store) learnErasures(node Node) error {
	record, err := s.decodeEraseRecord(node)
	if err != nil {
		return err
	}
	for _, event := range record.Events {
		s.rememberErasure(event.ID, event.Digest, record.Scrub)
	}
	return nil
}

// applyRecordState applies everything about a record except its event list.
// Records must be applied in chain order.
func (s *Store) applyRecordState(record eraseRecord, node Node) {
	for _, token := range record.Closed {
		if s.closedEntities[token.Salt] == nil {
			s.closedEntities[token.Salt] = map[string]bool{}
		}
		s.closedEntities[token.Salt][token.Token] = true
		s.entitySalt = token.Salt
	}
	for _, token := range record.Reopened {
		delete(s.closedEntities[token.Salt], token.Token)
	}
	if len(record.Events) > 0 {
		s.lastErasure = node.CreatedAt
	}
	if record.PlanID != "" {
		result := s.erasePlans[record.PlanID]
		result.PlanID = record.PlanID
		result.Records = append(result.Records, node.Hash)
		result.Erased += len(record.Events)
		s.erasePlans[record.PlanID] = result
		if record.Last {
			s.finishedPlans[record.PlanID] = true
		}
	}
}

func tokenFor(salt, entityID string) string {
	sum := sha256.Sum256([]byte(salt + "\x00" + entityID))
	return hex.EncodeToString(sum[:])
}

func (s *Store) entityClosed(entityID string) bool {
	if entityID == "" {
		return false
	}
	for salt, tokens := range s.closedEntities {
		if len(tokens) > 0 && tokens[tokenFor(salt, entityID)] {
			return true
		}
	}
	return false
}

func (s *Store) closeToken(entityID string) (entityToken, error) {
	if s.entitySalt == "" {
		raw := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, raw); err != nil {
			return entityToken{}, err
		}
		s.entitySalt = base64.RawStdEncoding.EncodeToString(raw)
	}
	return entityToken{Salt: s.entitySalt, Token: tokenFor(s.entitySalt, entityID)}, nil
}

// checkWritable refuses callers' writes to reserved types and closed entities.
func (s *Store) checkWritable(opts AppendOptions) error {
	if strings.HasPrefix(strings.TrimSpace(opts.Type), reservedTypePrefix) {
		return appErr(ErrValidation, "event types starting with %q are reserved", reservedTypePrefix)
	}
	if s.entityClosed(strings.TrimSpace(opts.EntityID)) {
		return appErr(ErrErased, "this entity was permanently erased; an eraser must reopen it before it can be written again")
	}
	return nil
}

func normalizeTexts(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func normalizeEraseRequest(request EraseRequest) (EraseRequest, error) {
	request.EntityIDs = normalizeTexts(request.EntityIDs)
	request.EventIDs = normalizeTexts(request.EventIDs)
	request.Reference = strings.TrimSpace(request.Reference)
	if len(request.EntityIDs) == 0 && len(request.EventIDs) == 0 {
		return request, appErr(ErrValidation, "name at least one entity or event to erase")
	}
	for _, id := range request.EventIDs {
		if err := validateHash(id); err != nil {
			return request, err
		}
	}
	if len(request.Mentions) > maxMentionTexts {
		return request, appErr(ErrValidation, "at most %d mention texts can be searched at once", maxMentionTexts)
	}
	for _, text := range request.Mentions {
		if len([]rune(strings.TrimSpace(text))) < minMentionLength {
			return request, appErr(ErrValidation, "mention texts must be at least %d characters", minMentionLength)
		}
	}
	if len(request.Reference) > maxReferenceLength {
		return request, appErr(ErrValidation, "reference must be at most %d characters", maxReferenceLength)
	}
	return request, nil
}

// PlanErase works out what an erasure would do and changes nothing.
func (s *Store) PlanErase(request EraseRequest) (ErasePlan, error) {
	request, err := normalizeEraseRequest(request)
	if err != nil {
		return ErasePlan{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.planErase(request)
}

func (s *Store) planErase(request EraseRequest) (ErasePlan, error) {
	root, err := s.currentRoot()
	if err != nil {
		return ErasePlan{}, err
	}
	if root != s.indexedRoot() {
		return ErasePlan{}, appErr(ErrIntegrity, "current root does not match the in-memory history index")
	}
	plan := ErasePlan{Root: root, Events: []EraseTarget{}, ClosesEntities: []string{}, Mentions: []EraseMention{}}
	erasable := func(node Node) bool {
		if isEraseMetadata(node) {
			return false
		}
		return !node.Erased || (request.ScrubMetadata && (node.EntityID != "" || node.Command != ""))
	}

	reasons := map[int]string{}
	for _, id := range request.EventIDs {
		position, ok := s.historyIndex[id]
		if !ok {
			return ErasePlan{}, appErr(ErrNotFound, "event %s was not found in this store", id)
		}
		if isEraseMetadata(s.metadata[position]) {
			return ErasePlan{}, appErr(ErrValidation, "event %s records an erasure and cannot be erased", id)
		}
		if erasable(s.metadata[position]) {
			reasons[position] = EraseReasonRequested
		}
	}
	entities := map[string]bool{}
	for _, id := range request.EntityIDs {
		entities[id] = false
	}
	for position, node := range s.metadata {
		if _, wanted := entities[node.EntityID]; wanted && !isEraseMetadata(node) {
			entities[node.EntityID] = true
			if erasable(node) {
				reasons[position] = EraseReasonRequested
			}
		}
	}
	for _, id := range request.EntityIDs {
		if !entities[id] {
			return ErasePlan{}, appErr(ErrNotFound, "no events were found for an entity in the request")
		}
		if !s.entityClosed(id) {
			plan.ClosesEntities = append(plan.ClosesEntities, id)
		}
	}
	if len(reasons) == 0 && len(plan.ClosesEntities) == 0 {
		return ErasePlan{}, appErr(ErrNotFound, "everything in the request is already erased")
	}

	matcher := newMentionMatcher(request.Mentions)
	hits := map[int][]int{}
	events := make([]facts.Event, 0, len(s.history))
	for position, hash := range s.history {
		meta := s.metadata[position]
		if meta.Erased || isEraseMetadata(meta) {
			continue
		}
		node, err := s.readNode(hash)
		if err != nil {
			return ErasePlan{}, err
		}
		payload, err := s.nodePayload(node)
		if err != nil {
			return ErasePlan{}, err
		}
		if found := matcher.match(meta, payload); len(found) > 0 {
			hits[position] = found
		}
		if event, ok := factOutline(meta, payload); ok {
			events = append(events, event)
		}
	}
	for position := range s.resurfacing(events, reasons) {
		reasons[position] = EraseReasonResurface
	}

	positions := make([]int, 0, len(reasons))
	for position := range reasons {
		positions = append(positions, position)
	}
	// Oldest first, so stopping part way never leaves an old value current.
	sort.Ints(positions)
	for _, position := range positions {
		node := s.metadata[position]
		plan.Events = append(plan.Events, EraseTarget{
			EventID: node.Hash, Type: node.Type, EntityID: node.EntityID,
			Actor: node.Actor, CreatedAt: node.CreatedAt, Reason: reasons[position],
		})
	}
	for position, node := range s.metadata {
		found, ok := hits[position]
		if _, erasing := reasons[position]; !ok || erasing {
			continue
		}
		if len(plan.Mentions) == maxMentions {
			plan.MentionsTruncated = true
			break
		}
		plan.Mentions = append(plan.Mentions, EraseMention{EventID: node.Hash, Type: node.Type, EntityID: node.EntityID, Texts: found})
	}
	strays, err := s.strayFiles()
	if err != nil {
		return ErasePlan{}, err
	}
	plan.StrayFiles = len(strays)
	plan.PlanID = planID(request, plan)
	return plan, nil
}

func isEraseMetadata(node Node) bool {
	return node.Type == EraseType && node.Role == EraserRole
}

// planID names exactly what a plan erases, so carrying it out can prove it is
// the plan that was reviewed.
func planID(request EraseRequest, plan ErasePlan) string {
	h := sha256.New()
	fmt.Fprintf(h, "%t\n%q\n", request.ScrubMetadata, request.Reference)
	for _, event := range plan.Events {
		fmt.Fprintf(h, "event %s\n", event.EventID)
	}
	for _, id := range plan.ClosesEntities {
		fmt.Fprintf(h, "close %q\n", id)
	}
	// Reopening and erasing an entity again is a new plan.
	fmt.Fprintf(h, "root %s\n", closureBase(plan))
	return "plan:" + hex.EncodeToString(h.Sum(nil))[:32]
}

// closureBase ties a plan that only closes entities to the history it was made
// against. A plan with events needs no such tie: an event is erased only once.
func closureBase(plan ErasePlan) string {
	if len(plan.Events) > 0 {
		return ""
	}
	return plan.Root
}

// factOutline keeps only the fields that decide which facts are current.
func factOutline(node Node, payload []byte) (facts.Event, bool) {
	var p facts.Payload
	if json.Unmarshal(payload, &p) != nil || (p.Predicate == "" && p.Retracts == "") {
		return facts.Event{}, false
	}
	raw, err := json.Marshal(facts.Payload{Predicate: p.Predicate, Supersedes: p.Supersedes, Retracts: p.Retracts})
	if err != nil {
		return facts.Event{}, false
	}
	return facts.Event{Hash: node.Hash, EntityID: node.EntityID, Payload: raw}, true
}

// resurfacing returns the positions of facts that would become current again if
// only the events in erasing were removed.
func (s *Store) resurfacing(events []facts.Event, erasing map[int]string) map[int]bool {
	added := map[int]bool{}
	gone := func(event facts.Event) bool {
		position := s.historyIndex[event.Hash]
		_, erased := erasing[position]
		return erased || added[position]
	}
	events = relatedFacts(events, gone)
	current := func(events []facts.Event) map[string]bool {
		out := map[string]bool{}
		for _, entity := range facts.Fold(events) {
			for _, fact := range entity.Current {
				out[fact.Hash] = true
			}
		}
		return out
	}
	before := current(events)
	for {
		kept := make([]facts.Event, 0, len(events))
		for _, event := range events {
			if !gone(event) {
				kept = append(kept, event)
			}
		}
		grew := false
		for hash := range current(kept) {
			if !before[hash] {
				added[s.historyIndex[hash]] = true
				grew = true
			}
		}
		if !grew {
			return added
		}
	}
}

// relatedFacts keeps the events of every entity that an erased event belongs
// to, or is linked to by a correction or retraction.
func relatedFacts(events []facts.Event, gone func(facts.Event) bool) []facts.Event {
	entityOf := make(map[string]string, len(events))
	for _, event := range events {
		entityOf[event.Hash] = event.EntityID
	}
	links := map[string][]string{}
	related := map[string]bool{}
	var queue []string
	for _, event := range events {
		var p facts.Payload
		_ = json.Unmarshal(event.Payload, &p)
		for _, target := range []string{p.Supersedes, p.Retracts} {
			if other, ok := entityOf[target]; ok && other != event.EntityID {
				links[event.EntityID] = append(links[event.EntityID], other)
				links[other] = append(links[other], event.EntityID)
			}
		}
		if gone(event) && !related[event.EntityID] {
			related[event.EntityID] = true
			queue = append(queue, event.EntityID)
		}
	}
	for len(queue) > 0 {
		entity := queue[0]
		queue = queue[1:]
		for _, other := range links[entity] {
			if !related[other] {
				related[other] = true
				queue = append(queue, other)
			}
		}
	}
	kept := make([]facts.Event, 0)
	for _, event := range events {
		if related[event.EntityID] {
			kept = append(kept, event)
		}
	}
	return kept
}

// Erase permanently removes the contents of the events in a plan. planID must
// come from PlanErase for the same request; if the plan has changed since, Erase
// refuses and changes nothing. Repeating a plan that was carried out returns
// its result.
func (s *Store) Erase(ctx Context, request EraseRequest, planID string) (EraseResult, error) {
	return s.EraseChecked(ctx, request, planID, nil)
}

// EraseChecked is Erase with a last check of the final plan. Nothing is erased
// when check returns an error.
func (s *Store) EraseChecked(ctx Context, request EraseRequest, planID string, check func(ErasePlan) error) (EraseResult, error) {
	request, err := normalizeEraseRequest(request)
	if err != nil {
		return EraseResult{}, err
	}
	planID = strings.TrimSpace(planID)
	if planID == "" {
		return EraseResult{}, appErr(ErrValidation, "plan_id is required; preview the erasure first")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An earlier erasure may have been recorded but failed part way, for
	// example on a full disk. Finish it before reporting or adding anything.
	if err := s.finishErasures(); err != nil {
		return EraseResult{}, err
	}
	if s.finishedPlans[planID] {
		result := s.erasePlans[planID]
		result.Records = append([]string(nil), result.Records...)
		result.Root, result.Replayed = s.indexedRoot(), true
		return result, nil
	}
	plan, err := s.planErase(request)
	if err != nil {
		return EraseResult{}, err
	}
	if plan.PlanID != planID {
		return EraseResult{}, appErr(ErrConflict, "the erasure is no longer what the preview showed; preview it again")
	}
	if check != nil {
		if err := check(plan); err != nil {
			return EraseResult{}, err
		}
	}
	// Strays go first: once a record exists, finishing after a crash only
	// looks at events in the history.
	if err := s.removeStrays(); err != nil {
		return EraseResult{}, err
	}
	ids := make([]string, 0, len(plan.Events))
	for _, event := range plan.Events {
		ids = append(ids, event.EventID)
	}
	var closed []entityToken
	for _, id := range plan.ClosesEntities {
		token, err := s.closeToken(id)
		if err != nil {
			return EraseResult{}, err
		}
		closed = append(closed, token)
	}
	if err := s.eraseEvents(ctx, ids, eraseRecord{
		PlanID: planID, Scrub: request.ScrubMetadata, Closed: closed, Reference: request.Reference,
	}); err != nil {
		return EraseResult{}, err
	}
	result := s.erasePlans[planID]
	result.Records = append([]string(nil), result.Records...)
	result.Root = s.indexedRoot()
	return result, nil
}

// eraseEvents records and carries out an erasure in as many records as it
// needs. Entities close with the first record.
func (s *Store) eraseEvents(ctx Context, ids []string, template eraseRecord) error {
	for first := true; first || len(ids) > 0; first = false {
		batch := ids[:min(len(ids), maxErasePerRecord)]
		ids = ids[len(batch):]
		record := template
		record.Last = len(ids) == 0
		if !first {
			record.Closed = nil
		}
		if err := s.commitErase(ctx, eraseCommand, time.Time{}, record, batch); err != nil {
			return err
		}
	}
	return nil
}

// commitErase appends one record and then blanks the events it names. If the
// process stops in between, the next open blanks them from the record.
func (s *Store) commitErase(ctx Context, command string, createdAt time.Time, record eraseRecord, ids []string) error {
	record.Events = make([]erasedEvent, 0, len(ids))
	for _, id := range ids {
		node, err := s.readNode(id)
		if err != nil {
			return err
		}
		digest, err := remainderDigest(remainder(node, record.Scrub))
		if err != nil {
			return err
		}
		record.Events = append(record.Events, erasedEvent{ID: id, Digest: digest})
	}
	hash, err := s.append(Context{Actor: ctx.Actor, Role: EraserRole}, AppendOptions{
		Type: EraseType, Command: command, Payload: record, CreatedAt: createdAt,
	}, nil)
	if err != nil {
		return err
	}
	for _, event := range record.Events {
		s.rememberErasure(event.ID, event.Digest, record.Scrub)
	}
	s.applyRecordState(record, s.metadata[len(s.metadata)-1])
	if s.afterEraseRecord != nil {
		if err := s.afterEraseRecord(); err != nil {
			return err
		}
	}
	for _, id := range ids {
		if err := s.blank(id); err != nil {
			return fmt.Errorf("erasure %s is recorded but not finished; repeat it or reopen the store: %w", hash, err)
		}
	}
	return nil
}

// pendingErasures lists erased events that are not blank yet.
func (s *Store) pendingErasures() []string {
	s.erasedMu.RLock()
	defer s.erasedMu.RUnlock()
	var pending []string
	for id, known := range s.erased {
		position, ok := s.historyIndex[id]
		if ok && (!s.metadata[position].Erased || !known.blanked(s.metadata[position])) {
			pending = append(pending, id)
		}
	}
	return pending
}

// finishErasures blanks every erased event that is not blank yet.
func (s *Store) finishErasures() error {
	for _, id := range s.pendingErasures() {
		if err := s.blank(id); err != nil {
			return err
		}
	}
	return nil
}

// blank removes the contents of one erased event from disk and memory, then
// reads it back to check.
func (s *Store) blank(id string) error {
	known, ok := s.erasureOf(id)
	if !ok {
		return appErr(ErrIntegrity, "node %s has no erasure record", id)
	}
	position, ok := s.historyIndex[id]
	if !ok {
		return appErr(ErrIntegrity, "erased node %s is not in the history", id)
	}
	node, err := s.readNode(id)
	if err != nil {
		return err
	}
	if !known.blanked(node) {
		raw, err := json.MarshalIndent(remainder(node, known.scrub), "", "  ")
		if err != nil {
			return err
		}
		if err := atomicWriteFile(s.NodePath(id), append(raw, '\n'), 0o600); err != nil {
			return err
		}
		if node, err = s.readNode(id); err != nil {
			return err
		}
		if !known.blanked(node) {
			return appErr(ErrIntegrity, "node %s still has its contents after erasing", id)
		}
	}
	s.metadata[position] = replayMetadata(node)
	if node.RequestID != "" {
		s.requestIndex[node.RequestID] = requestRecord{Hash: id, Erased: true}
	}
	return nil
}

// strayFiles lists everything in the node directory that is not in the
// history: events whose root update never happened, and temporary files.
func (s *Store) strayFiles() ([]string, error) {
	dir := filepath.Join(s.dir, "objects", "nodes")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var strays []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			if _, known := s.historyIndex["sha256:"+name]; known {
				continue
			}
		}
		if entry.Type().IsRegular() {
			strays = append(strays, filepath.Join(dir, entry.Name()))
		}
	}
	return strays, nil
}

func (s *Store) removeStrays() error {
	strays, err := s.strayFiles()
	if err != nil || len(strays) == 0 {
		return err
	}
	for _, path := range strays {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return syncDir(filepath.Join(s.dir, "objects", "nodes"))
}

// ReopenEntity lets an erased entity be written again. It restores nothing.
func (s *Store) ReopenEntity(ctx Context, entityID, reference string) (string, error) {
	entityID, reference = strings.TrimSpace(entityID), strings.TrimSpace(reference)
	if entityID == "" {
		return "", appErr(ErrValidation, "entity ID is required")
	}
	if len(reference) > maxReferenceLength {
		return "", appErr(ErrValidation, "reference must be at most %d characters", maxReferenceLength)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record := eraseRecord{Reference: reference}
	for salt, tokens := range s.closedEntities {
		if token := tokenFor(salt, entityID); tokens[token] {
			record.Reopened = append(record.Reopened, entityToken{Salt: salt, Token: token})
		}
	}
	if len(record.Reopened) == 0 {
		return "", appErr(ErrNotFound, "this entity is not closed")
	}
	if err := s.commitErase(ctx, reopenCommand, time.Time{}, record, nil); err != nil {
		return "", err
	}
	return s.indexedRoot(), nil
}

// LastErasure is when events were last erased, or the zero time. A snapshot
// taken before it may still hold erased contents.
func (s *Store) LastErasure() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErasure
}

// ExportErasures returns every erasure in this store, sealed with the data key.
// Keep it with the backups: ApplyErasures repeats it on a store restored from a
// snapshot that predates an erasure.
func (s *Store) ExportErasures() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := erasureList{Format: erasureListFormat, Events: []string{}, Scrubbed: []string{}, Closed: []entityToken{}}
	for _, hash := range s.history {
		if known, ok := s.erasureOf(hash); ok {
			if known.scrub {
				list.Scrubbed = append(list.Scrubbed, hash)
			} else {
				list.Events = append(list.Events, hash)
			}
		}
	}
	for salt, tokens := range s.closedEntities {
		for token := range tokens {
			list.Closed = append(list.Closed, entityToken{Salt: salt, Token: token})
		}
	}
	sort.Slice(list.Closed, func(i, j int) bool { return list.Closed[i].Token < list.Closed[j].Token })
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	sealed, err := encryptPayload(s.key, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sealed)
}

// ApplyResult reports what ApplyErasures did.
type ApplyResult struct {
	Root   string `json:"root"`
	Erased int    `json:"erased"`
	// Closed counts the entities this call closed.
	Closed int `json:"closed_entities"`
	// Absent counts listed events that this store does not hold, which is
	// normal when they were written after the snapshot.
	Absent int `json:"absent"`
}

// ApplyErasures repeats the erasures in an exported list on this store. It is
// safe to run more than once.
func (s *Store) ApplyErasures(ctx Context, exported []byte) (ApplyResult, error) {
	var sealed EncryptedPayload
	if err := json.Unmarshal(exported, &sealed); err != nil {
		return ApplyResult{}, appErr(ErrValidation, "erasure list is not valid JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := decryptPayload(s.key, &sealed)
	if err != nil {
		return ApplyResult{}, appErr(ErrValidation, "erasure list was not exported with this store's data key")
	}
	var list erasureList
	if err := json.Unmarshal(raw, &list); err != nil || list.Format != erasureListFormat {
		return ApplyResult{}, appErr(ErrValidation, "unsupported erasure list")
	}
	var result ApplyResult
	pick := func(ids []string, scrub bool) []string {
		var out []string
		for _, id := range ids {
			position, ok := s.historyIndex[id]
			if !ok {
				result.Absent++
				continue
			}
			known, erased := s.erasureOf(id)
			if (!erased || (scrub && !known.scrub)) && !isEraseMetadata(s.metadata[position]) {
				out = append(out, id)
			}
		}
		return out
	}
	plain, scrubbed := pick(list.Events, false), pick(list.Scrubbed, true)
	var closed []entityToken
	for _, token := range list.Closed {
		if !s.closedEntities[token.Salt][token.Token] {
			closed = append(closed, token)
		}
	}
	if err := s.removeStrays(); err != nil {
		return ApplyResult{}, err
	}
	const reference = "reapplied after restore"
	if len(plain) > 0 || len(closed) > 0 {
		if err := s.eraseEvents(ctx, plain, eraseRecord{Closed: closed, Reference: reference}); err != nil {
			return ApplyResult{}, err
		}
	}
	if len(scrubbed) > 0 {
		if err := s.eraseEvents(ctx, scrubbed, eraseRecord{Scrub: true, Reference: reference}); err != nil {
			return ApplyResult{}, err
		}
	}
	result.Erased, result.Closed, result.Root = len(plain)+len(scrubbed), len(closed), s.indexedRoot()
	return result, nil
}

// migrateEraseRecord repeats a record in a migrated store, where every event
// has a new hash.
func (s *Store) migrateEraseRecord(record eraseRecord, node Node, hashes map[string]string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(record.Events))
	for _, event := range record.Events {
		mapped, ok := hashes[event.ID]
		if !ok {
			return "", appErr(ErrIntegrity, "erasure record %s names an event outside the history", node.Hash)
		}
		ids = append(ids, mapped)
	}
	if err := s.commitErase(Context{Actor: node.Actor}, node.Command, node.CreatedAt, record, ids); err != nil {
		return "", err
	}
	return s.indexedRoot(), nil
}

type mentionMatcher struct {
	texts  []string
	digits []string
}

func newMentionMatcher(texts []string) mentionMatcher {
	var m mentionMatcher
	for _, text := range texts {
		text = strings.ToLower(strings.TrimSpace(text))
		m.texts = append(m.texts, text)
		m.digits = append(m.digits, phoneDigits(text))
	}
	return m
}

// phoneDigits returns the digits of a text that looks like a phone number, so
// (206) 555-0100 also finds 206-555-0100. Other texts return "".
func phoneDigits(text string) string {
	digits := onlyDigits(text)
	if len(digits) < 7 || strings.Trim(text, "0123456789 ()+-./") != "" {
		return ""
	}
	return digits
}

func onlyDigits(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, text)
}

// match returns the positions of the texts found in an event.
func (m mentionMatcher) match(node Node, payload []byte) []int {
	if len(m.texts) == 0 {
		return nil
	}
	values := []string{node.EntityID, node.Command}
	var decoded any
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.UseNumber()
	if decoder.Decode(&decoded) == nil {
		values = collectTexts(decoded, values)
	}
	var found []int
	for i, text := range m.texts {
		for _, value := range values {
			if strings.Contains(strings.ToLower(value), text) ||
				(m.digits[i] != "" && strings.Contains(onlyDigits(value), m.digits[i])) {
				found = append(found, i)
				break
			}
		}
	}
	return found
}

func collectTexts(value any, out []string) []string {
	switch v := value.(type) {
	case string:
		return append(out, strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, v))
	case json.Number:
		return append(out, v.String())
	case []any:
		for _, item := range v {
			out = collectTexts(item, out)
		}
	case map[string]any:
		for key, item := range v {
			out = collectTexts(item, append(out, key))
		}
	}
	return out
}
