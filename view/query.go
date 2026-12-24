package view

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kyle-visner/stellarjay"
)

// Op is how a Filter compares a field with its value.
type Op string

const (
	Is       Op = "is"
	IsNot    Op = "is_not"
	In       Op = "in" // the filter's value is a list
	Contains Op = "contains"
	Less     Op = "less"
	AtMost   Op = "at_most"
	More     Op = "more"
	AtLeast  Op = "at_least"
	Exists   Op = "exists"
	Missing  Op = "missing"
)

// Filter keeps the records whose field passes one comparison.
//
// A field is a predicate, or a predicate and the keys inside its value joined
// with dots, such as "membership.level". When the field is a list, the filter
// passes if any item does, except that IsNot needs every item to differ.
//
// Text compares without regard to case. Less and its relatives compare numbers
// with numbers and text with text, so dates work when they are all written the
// same way, such as 2026-12-23. A record without the field, or with null in it,
// passes only IsNot and Missing.
type Filter struct {
	Field string `json:"field"`
	Op    Op     `json:"op"`
	Value any    `json:"value,omitempty"`
}

// Order sorts by one field. Records without it come last either way.
type Order struct {
	Field string `json:"field"`
	Desc  bool   `json:"desc,omitempty"`
}

// Query selects records. The zero Query returns every record by entity ID.
type Query struct {
	// EntityPrefix keeps entities whose ID starts with it, such as "business:".
	EntityPrefix string `json:"entity_prefix,omitempty"`
	// Search keeps records that contain every word of it somewhere in their
	// values. A phone number matches however it is written.
	Search string `json:"search,omitempty"`
	// Where lists filters that must all pass.
	Where  []Filter `json:"where,omitempty"`
	Sort   []Order  `json:"sort,omitempty"`
	Offset int      `json:"offset,omitempty"`
	// Limit is the most records to return. Zero means no limit.
	Limit int `json:"limit,omitempty"`
}

// Result is one page of matching records.
type Result struct {
	// Root is the store's history tip that this result reflects.
	Root string `json:"root"`
	// Total counts every match, not only the ones on this page.
	Total   int      `json:"total"`
	Records []Record `json:"records"`
}

// Query returns the records that match q.
func (v *View) Query(q Query) (Result, error) {
	where, err := prepare(q)
	if err != nil {
		return Result{}, err
	}
	words := strings.Fields(strings.ToLower(q.Search))
	phone := phoneDigits(strings.TrimSpace(q.Search))
	result := Result{Records: []Record{}}
	err = v.read(func() error {
		result.Root = v.root
		var found []match
		for id, ent := range v.entities {
			if ent.record == nil || !strings.HasPrefix(id, q.EntityPrefix) || !ent.record.contains(words, phone) || !ent.record.passes(where) {
				continue
			}
			hit := match{record: ent.record}
			for _, order := range q.Sort {
				hit.keys = append(hit.keys, sortKey(ent.record.field(order.Field)))
			}
			found = append(found, hit)
		}
		sort.Slice(found, func(i, j int) bool { return before(found[i], found[j], q.Sort) })
		result.Total = len(found)
		found = found[min(q.Offset, len(found)):]
		if q.Limit > 0 {
			found = found[:min(q.Limit, len(found))]
		}
		for _, hit := range found {
			result.Records = append(result.Records, *hit.record)
		}
		return nil
	})
	return result, err
}

func invalid(format string, args ...any) error {
	return &stellarjay.AppError{Code: stellarjay.ErrValidation, Message: fmt.Sprintf(format, args...)}
}

// prepare checks a query and brings filter values into the form records use.
func prepare(q Query) ([]Filter, error) {
	if q.Offset < 0 || q.Limit < 0 {
		return nil, invalid("offset and limit must not be negative")
	}
	for _, order := range q.Sort {
		if order.Field == "" {
			return nil, invalid("a sort needs a field")
		}
	}
	where := make([]Filter, len(q.Where))
	for i, filter := range q.Where {
		if filter.Field == "" {
			return nil, invalid("a filter needs a field")
		}
		raw, err := json.Marshal(filter.Value)
		if err != nil {
			return nil, invalid("filter value for %q: %v", filter.Field, err)
		}
		if filter.Value, err = (names{}).decode(raw); err != nil {
			return nil, invalid("filter value for %q: %v", filter.Field, err)
		}
		switch filter.Op {
		case Exists, Missing:
		case In:
			if _, ok := filter.Value.([]any); !ok {
				return nil, invalid("filter %q on %q needs a list", filter.Op, filter.Field)
			}
		case Contains:
			if _, ok := filter.Value.(string); !ok {
				return nil, invalid("filter %q on %q needs text", filter.Op, filter.Field)
			}
		case Is, IsNot, Less, AtMost, More, AtLeast:
			switch filter.Value.(type) {
			case nil, []any, map[string]any:
				return nil, invalid("filter %q on %q needs one text, number, true or false", filter.Op, filter.Field)
			}
		default:
			return nil, invalid("unknown filter %q", filter.Op)
		}
		where[i] = filter
	}
	return where, nil
}

func (r *Record) contains(words []string, phone string) bool {
	if phone != "" && strings.Contains(r.text, phone) {
		return true
	}
	for _, word := range words {
		if !strings.Contains(r.text, word) {
			return false
		}
	}
	return true
}

func (r *Record) passes(where []Filter) bool {
	for _, filter := range where {
		if !filter.passes(r.field(filter.Field)) {
			return false
		}
	}
	return true
}

// Field returns the value at a field path, as described at Filter.
func (r Record) Field(path string) any { return r.field(path) }

func (r *Record) field(path string) any {
	if fact, ok := r.Facts[path]; ok {
		return fact.Value
	}
	// A predicate may contain dots itself, so try the longest one first.
	for end := strings.LastIndexByte(path, '.'); end > 0; end = strings.LastIndexByte(path[:end], '.') {
		if fact, ok := r.Facts[path[:end]]; ok {
			value := fact.Value
			for _, key := range strings.Split(path[end+1:], ".") {
				object, _ := value.(map[string]any)
				value = object[key]
			}
			return value
		}
	}
	return nil
}

func (f Filter) passes(value any) bool {
	switch f.Op {
	case Exists:
		return value != nil
	case Missing:
		return value == nil
	case IsNot:
		return !Filter{Op: Is, Value: f.Value}.passes(value)
	}
	if items, ok := value.([]any); ok {
		for _, item := range items {
			if f.passes(item) {
				return true
			}
		}
		return false
	}
	switch f.Op {
	case In:
		for _, option := range f.Value.([]any) {
			if order, ok := compare(value, option); ok && order == 0 {
				return true
			}
		}
		return false
	case Contains:
		text, ok := value.(string)
		return ok && strings.Contains(strings.ToLower(text), strings.ToLower(f.Value.(string)))
	}
	order, ok := compare(value, f.Value)
	if !ok {
		return false
	}
	switch f.Op {
	case Is:
		return order == 0
	case Less:
		return order < 0
	case AtMost:
		return order <= 0
	case More:
		return order > 0
	default:
		return order >= 0
	}
}

// compare orders two values of the same kind. ok is false for values that have
// no order between them.
func compare(a, b any) (order int, ok bool) {
	switch a := a.(type) {
	case string:
		if b, ok := b.(string); ok {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b)), true
		}
	case bool:
		if b, ok := b.(bool); ok {
			switch {
			case a == b:
				return 0, true
			case b:
				return -1, true
			}
			return 1, true
		}
	case float64, json.Number:
		return compareNumbers(a, b)
	}
	return 0, false
}

func compareNumbers(a, b any) (int, bool) {
	if a, ok := a.(json.Number); ok {
		if b, ok := b.(json.Number); ok && a == b {
			return 0, true
		}
	}
	x, xok := asFloat(a)
	y, yok := asFloat(b)
	switch {
	case !xok || !yok:
		return 0, false
	case x < y:
		return -1, true
	case x > y:
		return 1, true
	}
	// Two different large integers can round to the same float64.
	if a, ok := a.(json.Number); ok {
		if b, ok := b.(json.Number); ok {
			return strings.Compare(a.String(), b.String()), true
		}
	}
	return 0, true
}

func asFloat(value any) (float64, bool) {
	switch value := value.(type) {
	case float64:
		return value, true
	case json.Number:
		number, err := value.Float64()
		return number, err == nil
	}
	return 0, false
}

type match struct {
	record *Record
	keys   []any
}

// sortKey reduces a value to something that sorts: a list sorts by its first
// item, and an object like a missing value.
func sortKey(value any) any {
	if items, ok := value.([]any); ok {
		if len(items) == 0 {
			return nil
		}
		value = items[0]
	}
	switch value := value.(type) {
	case string:
		return strings.ToLower(value)
	case []any, map[string]any:
		return nil
	}
	return value
}

// before puts numbers ahead of text and text ahead of true and false, so that a
// field with mixed kinds still has one fixed order.
func before(a, b match, sorts []Order) bool {
	for i, order := range sorts {
		x, y := a.keys[i], b.keys[i]
		if x == nil || y == nil {
			if (x == nil) != (y == nil) {
				return y == nil
			}
			continue
		}
		result, ok := compare(x, y)
		if !ok {
			result = kindRank(x) - kindRank(y)
		}
		if result != 0 {
			return (result < 0) != order.Desc
		}
	}
	return a.record.EntityID < b.record.EntityID
}

func kindRank(value any) int {
	switch value.(type) {
	case string:
		return 1
	case bool:
		return 2
	}
	return 0
}
