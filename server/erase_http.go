package server

import (
	"net/http"

	"github.com/kyle-visner/stellarjay"
)

type eraseHTTPRequest struct {
	stellarjay.EraseRequest
	PlanID string `json:"plan_id,omitempty"`
}

// What happened to the archives in the managed backup directory.
const (
	snapshotsReplaced      = "replaced"
	snapshotsNotConfigured = "not_configured"
	snapshotsPending       = "pending"
)

func (a *API) decodeErase(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !hasJSONContentType(r) {
		writeError(w, http.StatusUnsupportedMediaType, stellarjay.ErrValidation, "Content-Type must be application/json")
		return false
	}
	if err := decodeJSON(w, r, a.maxBody, dst); err != nil {
		writeDecodeError(w, err)
		return false
	}
	return true
}

// authorizePlan checks every event the plan would erase, including the ones
// Stellar Jay added, against the credential's allow block.
func authorizePlan(principal Principal, plan stellarjay.ErasePlan) error {
	for _, event := range plan.Events {
		if err := principal.Allow.authorizeErase(event.Type); err != nil {
			return &stellarjay.AppError{Code: stellarjay.ErrPermission, Message: err.Error()}
		}
	}
	return nil
}

func (a *API) previewErase(w http.ResponseWriter, r *http.Request) {
	setRequestAudit(w, "erase_preview", "failed", "", 0)
	var request eraseHTTPRequest
	if !a.decodeErase(w, r, &request) {
		return
	}
	if request.PlanID != "" {
		writeError(w, http.StatusBadRequest, stellarjay.ErrValidation, "a preview does not take a plan_id")
		return
	}
	plan, err := a.store.PlanErase(request.EraseRequest)
	if err == nil {
		err = authorizePlan(principalFromContext(r.Context()), plan)
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	setRequestAudit(w, "erase_preview", "planned", plan.Root, len(plan.Events))
	writeJSON(w, http.StatusOK, plan)
}

func (a *API) erase(w http.ResponseWriter, r *http.Request) {
	setRequestAudit(w, "erase", "failed", "", 0)
	var request eraseHTTPRequest
	if !a.decodeErase(w, r, &request) {
		return
	}
	principal := principalFromContext(r.Context())
	result, err := a.store.EraseChecked(
		stellarjay.Context{Actor: principal.ID, Role: principal.Role.String()},
		request.EraseRequest, request.PlanID,
		func(plan stellarjay.ErasePlan) error { return authorizePlan(principal, plan) },
	)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	setRequestAudit(w, "erase", "erased", result.Root, result.Erased)
	writeJSON(w, http.StatusOK, struct {
		stellarjay.EraseResult
		LocalSnapshots string `json:"local_snapshots"`
	}{result, a.replaceSnapshots()})
}

// replaceSnapshots swaps the local archives for one taken after the erasure.
// The erasure already happened, so a failure is reported and not returned; the
// next successful snapshot removes the old archives.
func (a *API) replaceSnapshots() string {
	if a.backupDir == "" {
		return snapshotsNotConfigured
	}
	a.snapshotMu.Lock()
	defer a.snapshotMu.Unlock()
	_, clean, err := a.takeSnapshot()
	if err != nil {
		a.logger.Error("snapshot after an erasure failed; older snapshots are kept", "error", err)
	}
	if err != nil || !clean {
		return snapshotsPending
	}
	return snapshotsReplaced
}

func (a *API) reopenEntity(w http.ResponseWriter, r *http.Request) {
	setRequestAudit(w, "erase_reopen", "failed", "", 0)
	var request struct {
		EntityID  string `json:"entity_id"`
		Reference string `json:"reference,omitempty"`
	}
	if !a.decodeErase(w, r, &request) {
		return
	}
	principal := principalFromContext(r.Context())
	if principal.Allow != nil {
		writeError(w, http.StatusForbidden, stellarjay.ErrPermission, "a credential with an allow block cannot reopen an entity")
		return
	}
	root, err := a.store.ReopenEntity(stellarjay.Context{Actor: principal.ID}, request.EntityID, request.Reference)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	setRequestAudit(w, "erase_reopen", "reopened", root, 0)
	writeJSON(w, http.StatusOK, map[string]string{"entity_id": request.EntityID, "root": root})
}

func (a *API) exportErasures(w http.ResponseWriter, _ *http.Request) {
	setRequestAudit(w, "erasures_export", "failed", "", 0)
	list, err := a.store.ExportErasures()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	setRequestAudit(w, "erasures_export", "exported", "", 0)
	writeRawJSON(w, http.StatusOK, list)
}
