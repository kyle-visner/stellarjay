package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kyle-visner/stellarjay"
)

func newEraseAPI(t *testing.T) (testAPI, string, string) {
	t.Helper()
	eraser, scoped := strings.Repeat("e", 64), strings.Repeat("s", 64)
	api := newTestAPIWithOptions(t, func(options *Options) {
		options.Auth = writeAuth(t, []map[string]any{
			{"id": "reader-agent", "role": "reader", "sha256": digestToken(strings.Repeat("r", 64))},
			{"id": "writer-agent", "role": "writer", "sha256": digestToken(strings.Repeat("w", 64))},
			{"id": "admin-agent", "role": "admin", "sha256": digestToken(strings.Repeat("a", 64))},
			{"id": "eraser-agent", "role": "eraser", "sha256": digestToken(eraser)},
			{"id": "scoped-eraser", "role": "eraser", "sha256": digestToken(scoped), "allow": map[string]any{"types": []string{"crm.*"}}},
		})
	})
	return api, eraser, scoped
}

func (api testAPI) add(t *testing.T, key, eventType, entity, payload string) string {
	t.Helper()
	root, err := api.store.CurrentRoot()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"type":"` + eventType + `","entity_id":"` + entity + `","command":"add","payload":` + payload + `,"expected_root":"` + root + `"}`
	response := api.request(t, http.MethodPost, "/v1/events", api.tokens["writer-agent"], key, body)
	if response.Code != http.StatusCreated {
		t.Fatalf("append = %d %s", response.Code, response.Body)
	}
	var out struct{ Hash string }
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Hash
}

func TestEraseOverHTTP(t *testing.T) {
	api, eraser, scoped := newEraseAPI(t)
	hash := api.add(t, "request-1", "crm.person", "person:1", `{"email":"ada@example.com"}`)
	api.add(t, "request-2", "books.invoice", "person:1", `{"total":5}`)
	if got := api.request(t, http.MethodPost, "/v1/admin/snapshots", api.tokens["admin-agent"], "", "").Code; got != http.StatusCreated {
		t.Fatalf("snapshot = %d", got)
	}
	before, _ := filepath.Glob(filepath.Join(api.backup, "*.tar.gz"))

	request := `{"entity_ids":["person:1"]}`
	for name, token := range map[string]string{
		"reader": api.tokens["reader-agent"], "writer": api.tokens["writer-agent"],
		"admin": api.tokens["admin-agent"], "scoped eraser": scoped,
	} {
		for _, path := range []string{"/v1/erasures/preview"} {
			if got := api.request(t, http.MethodPost, path, token, "", request).Code; got != http.StatusForbidden {
				t.Fatalf("%s %s = %d", name, path, got)
			}
		}
	}
	preview := api.request(t, http.MethodPost, "/v1/erasures/preview", eraser, "", request)
	var plan struct {
		PlanID string `json:"plan_id"`
		Events []any  `json:"events"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &plan); err != nil || preview.Code != http.StatusOK || len(plan.Events) != 2 {
		t.Fatalf("preview = %d %s", preview.Code, preview.Body)
	}
	confirmed := `{"entity_ids":["person:1"],"plan_id":"` + plan.PlanID + `"}`
	for name, token := range map[string]string{"writer": api.tokens["writer-agent"], "admin": api.tokens["admin-agent"], "scoped eraser": scoped} {
		if got := api.request(t, http.MethodPost, "/v1/erasures", token, "", confirmed).Code; got != http.StatusForbidden {
			t.Fatalf("%s erase = %d", name, got)
		}
	}
	if got := api.request(t, http.MethodPost, "/v1/erasures", eraser, "", `{"entity_ids":["person:1"],"plan_id":"plan:stale"}`).Code; got != http.StatusConflict {
		t.Fatalf("stale plan = %d", got)
	}
	done := api.request(t, http.MethodPost, "/v1/erasures", eraser, "", confirmed)
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), `"erased":2`) || !strings.Contains(done.Body.String(), `"local_snapshots":"replaced"`) {
		t.Fatalf("erase = %d %s", done.Code, done.Body)
	}
	after, _ := filepath.Glob(filepath.Join(api.backup, "*.tar.gz"))
	if len(before) != 1 || len(after) != 1 || before[0] == after[0] {
		t.Fatalf("archives before %v, after %v", before, after)
	}

	page := api.request(t, http.MethodGet, "/v1/events?include_payload=true", api.tokens["reader-agent"], "", "")
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), "ada@") || strings.Count(page.Body.String(), `"erased":true,"payload":null`) != 2 || !strings.Contains(page.Body.String(), hash) {
		t.Fatalf("events = %d %s", page.Code, page.Body)
	}
	if got := api.request(t, http.MethodPost, "/v1/admin/verify", api.tokens["admin-agent"], "", "").Code; got != http.StatusOK {
		t.Fatalf("verify = %d", got)
	}
	root, _ := api.store.CurrentRoot()
	write := `{"type":"crm.person","entity_id":"person:1","command":"add","payload":{},"expected_root":"` + root + `"}`
	if got := api.request(t, http.MethodPost, "/v1/events", api.tokens["writer-agent"], "request-3", write); got.Code != http.StatusGone || !strings.Contains(got.Body.String(), `"code":"erased"`) {
		t.Fatalf("write to an erased entity = %d %s", got.Code, got.Body)
	}
	if got := api.request(t, http.MethodPost, "/v1/events", eraser, "request-4", strings.Replace(write, "person:1", "person:2", 1)).Code; got != http.StatusForbidden {
		t.Fatalf("eraser append = %d", got)
	}
	reopen := `{"entity_id":"person:1"}`
	if got := api.request(t, http.MethodPost, "/v1/erasures/reopen", scoped, "", reopen).Code; got != http.StatusForbidden {
		t.Fatalf("scoped reopen = %d", got)
	}
	if got := api.request(t, http.MethodPost, "/v1/erasures/reopen", eraser, "", reopen).Code; got != http.StatusOK {
		t.Fatalf("reopen = %d", got)
	}
	api.add(t, "request-5", "crm.person", "person:1", `{}`)
	list := api.request(t, http.MethodGet, "/v1/admin/erasures", api.tokens["admin-agent"], "", "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "ciphertext") {
		t.Fatalf("list = %d %s", list.Code, list.Body)
	}
	if strings.Contains(api.logs.String(), "ada@") || !strings.Contains(api.logs.String(), `"operation":"erase","outcome":"erased"`) {
		t.Fatalf("logs = %s", api.logs)
	}
}

func TestScopedEraserStaysInsideItsTypes(t *testing.T) {
	api, _, scoped := newEraseAPI(t)
	api.add(t, "request-1", "crm.person", "person:1", `{"email":"ada@example.com"}`)
	preview := api.request(t, http.MethodPost, "/v1/erasures/preview", scoped, "", `{"entity_ids":["person:1"]}`)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", preview.Code, preview.Body)
	}
}

func TestFailedSnapshotKeepsOldArchivesUntilTheNextOne(t *testing.T) {
	api, eraser, _ := newEraseAPI(t)
	api.add(t, "request-1", "crm.person", "person:1", `{"email":"ada@example.com"}`)
	snapshot := func() int {
		return api.request(t, http.MethodPost, "/v1/admin/snapshots", api.tokens["admin-agent"], "", "").Code
	}
	snapshot()
	available := api.api.availableBytes
	api.api.availableBytes = func(string) (uint64, error) { return 0, nil }
	plan, err := api.store.PlanErase(eraseEntity("person:1"))
	if err != nil {
		t.Fatal(err)
	}
	done := api.request(t, http.MethodPost, "/v1/erasures", eraser, "", `{"entity_ids":["person:1"],"plan_id":"`+plan.PlanID+`"}`)
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), `"local_snapshots":"pending"`) {
		t.Fatalf("erase = %d %s", done.Code, done.Body)
	}
	old, _ := os.ReadDir(api.backup)
	api.api.availableBytes = available
	if len(old) != 1 || snapshot() != http.StatusCreated {
		t.Fatalf("archives = %v", old)
	}
	now, _ := os.ReadDir(api.backup)
	if len(now) != 1 || now[0].Name() == old[0].Name() {
		t.Fatalf("archives = %v", now)
	}
}

func eraseEntity(id string) stellarjay.EraseRequest {
	return stellarjay.EraseRequest{EntityIDs: []string{id}}
}
