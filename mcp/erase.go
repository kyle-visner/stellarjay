package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kyle-visner/stellarjay/client"
)

func eraseTool() tool {
	return tool{
		Name: "erase_data", Title: "Erase data permanently", Destructive: true,
		Description: "Use only when someone with the authority to decide has asked for data to be gone for good, such as a person asking for their details to be removed. " +
			"This cannot be undone. To take back a wrong or outdated fact, use retract_fact or undo_changes instead. " +
			"By default this is a preview: it lists the events that would be erased, including earlier values that would otherwise become current again, and other events that contain the texts in mentions. " +
			"Check the preview against what was asked, then call again with the same arguments, its plan_id and confirm: true. " +
			"Erasing an entity also closes it, so an import cannot add it back. Needs a token with the eraser role.",
		Schema: object(nil, map[string]any{
			"entity_ids":     list("Entities to erase completely. Every event of each one goes, and the entity is closed to new writes."),
			"event_ids":      list("Hashes of single events to erase, from get_entity, list_changes or the mentions in a preview."),
			"mentions":       list("Names, email addresses or phone numbers to look for in all other events. Matches are listed in the preview and are not erased; add their hashes to event_ids to erase them."),
			"scrub_metadata": map[string]any{"type": "boolean", "description": "Also blank the entity ID and command of each event. Set it when the entity ID itself identifies a person, such as an email address."},
			"reference":      str("Where the request came from, such as a ticket number. Kept in history, so never put personal data in it."),
			"plan_id":        str("The plan_id the preview returned. Required with confirm."),
			"confirm":        map[string]any{"type": "boolean", "description": "Set true to erase. Leave unset for a preview."},
		}),
		run: eraseData,
	}
}

func list(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func eraseData(ctx context.Context, c *client.Client, raw json.RawMessage) (any, error) {
	var a struct {
		EntityIDs     []string `json:"entity_ids"`
		EventIDs      []string `json:"event_ids"`
		Mentions      []string `json:"mentions"`
		ScrubMetadata bool     `json:"scrub_metadata"`
		Reference     string   `json:"reference"`
		PlanID        string   `json:"plan_id"`
		Confirm       bool     `json:"confirm"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if len(a.EntityIDs) == 0 && len(a.EventIDs) == 0 {
		return nil, errors.New("name at least one entity in entity_ids or event in event_ids")
	}
	req := client.EraseRequest{
		EntityIDs: a.EntityIDs, EventIDs: a.EventIDs, Mentions: a.Mentions,
		ScrubMetadata: a.ScrubMetadata, Reference: a.Reference,
	}
	if !a.Confirm {
		plan, err := c.PreviewErase(ctx, req)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"dry_run": true, "plan_id": plan.PlanID, "count": len(plan.Events), "would_erase": plan.Events,
			"closes_entities": plan.ClosesEntities, "mentions": plan.Mentions,
			"mentions_truncated": plan.MentionsTruncated, "stray_files": plan.StrayFiles, "root": plan.Root,
			"next": "Check this against what was asked. To erase, which cannot be undone, call erase_data again with the same arguments, plan_id " + plan.PlanID + " and confirm: true.",
		}, nil
	}
	if a.PlanID == "" {
		return nil, errors.New("confirm needs the plan_id from the preview, so it erases exactly what the preview showed")
	}
	if err := checkWritable(ctx); err != nil {
		return nil, err
	}
	return c.Erase(ctx, req, a.PlanID)
}
