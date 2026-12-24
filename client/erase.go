package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const erasePath = "/v1/erasures"

// EraseRequest selects what to erase permanently. It needs an eraser token.
type EraseRequest struct {
	EntityIDs     []string `json:"entity_ids,omitempty"`
	EventIDs      []string `json:"event_ids,omitempty"`
	Mentions      []string `json:"mentions,omitempty"`
	ScrubMetadata bool     `json:"scrub_metadata,omitempty"`
	Reference     string   `json:"reference,omitempty"`
}

// EraseTarget is one event an erasure removes.
type EraseTarget struct {
	EventID   string    `json:"event_id"`
	Type      string    `json:"type"`
	EntityID  string    `json:"entity_id,omitempty"`
	Actor     string    `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
	// Reason is "requested", or "would_resurface" for an earlier fact that
	// would become current again if it were left.
	Reason string `json:"reason"`
}

// EraseMention is an event outside the plan that contains a searched text.
// Texts holds positions in EraseRequest.Mentions.
type EraseMention struct {
	EventID  string `json:"event_id"`
	Type     string `json:"type"`
	EntityID string `json:"entity_id,omitempty"`
	Texts    []int  `json:"texts"`
}

// ErasePlan is what an erasure would do.
type ErasePlan struct {
	PlanID            string         `json:"plan_id"`
	Root              string         `json:"root"`
	Events            []EraseTarget  `json:"events"`
	ClosesEntities    []string       `json:"closes_entities"`
	Mentions          []EraseMention `json:"mentions"`
	MentionsTruncated bool           `json:"mentions_truncated"`
	StrayFiles        int            `json:"stray_files"`
}

// EraseResult is a completed erasure. LocalSnapshots is "replaced",
// "not_configured", or "pending" when old local archives remain until the next
// successful snapshot.
type EraseResult struct {
	PlanID         string   `json:"plan_id"`
	Root           string   `json:"root"`
	Records        []string `json:"records"`
	Erased         int      `json:"erased"`
	Replayed       bool     `json:"replayed"`
	LocalSnapshots string   `json:"local_snapshots"`
}

// PreviewErase returns what req would erase and changes nothing.
func (c *Client) PreviewErase(ctx context.Context, req EraseRequest) (ErasePlan, error) {
	var plan ErasePlan
	raw, err := json.Marshal(req)
	if err != nil {
		return plan, err
	}
	err = c.do(ctx, http.MethodPost, erasePath+"/preview", raw, "", &plan)
	return plan, err
}

// Erase carries out the plan PreviewErase returned for the same req. It cannot
// be undone. Repeating it returns the first result.
func (c *Client) Erase(ctx context.Context, req EraseRequest, planID string) (EraseResult, error) {
	var result EraseResult
	if strings.TrimSpace(planID) == "" {
		return result, errors.New("plan ID is required; call PreviewErase first")
	}
	raw, err := json.Marshal(struct {
		EraseRequest
		PlanID string `json:"plan_id"`
	}{req, planID})
	if err != nil {
		return result, err
	}
	err = c.do(ctx, http.MethodPost, erasePath, raw, "", &result)
	return result, err
}

// ReopenEntity lets an erased entity be written again and returns the new root.
func (c *Client) ReopenEntity(ctx context.Context, entityID, reference string) (string, error) {
	raw, err := json.Marshal(map[string]string{"entity_id": entityID, "reference": reference})
	if err != nil {
		return "", err
	}
	var out struct {
		Root string `json:"root"`
	}
	err = c.do(ctx, http.MethodPost, erasePath+"/reopen", raw, "", &out)
	return out.Root, err
}
