package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func asMCP(r *http.Request) { r.Header.Set("X-CS-AI-Source", "mcp") }

func draftConfig() Config {
	c := adminConfig()
	c.AdminNumbers = []string{"6281234567890"}
	return c
}

func jsonBody(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return v
}

func patchDraft(t *testing.T, b *Bridge, changes map[string]any, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return adminReq(t, b, http.MethodPatch, "/cs-ai/api/draft", jsonBody(t, map[string]any{"changes": changes, "note": "uji"}),
		"application/json", mutate...)
}

func TestDraftFromMCPNeedsAdminApply(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	before := b.settings.Get()

	rec := patchDraft(t, b, map[string]any{
		"instructions": "Instruksi baru dari Claude",
		"packages":     []map[string]any{{"code": "3x", "name": "3× sepekan", "price": "Rp249.000", "detail": "12 pertemuan"}},
	}, asMCP)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	view := decode[DraftView](t, rec)
	if len(view.Fields) != 2 || view.Draft == nil || view.Draft.Source != sourceMCP {
		t.Fatalf("draft view: %+v", view)
	}
	if got := b.settings.Get(); got.Instructions != before.Instructions || len(got.Packages) != len(before.Packages) {
		t.Fatal("a draft must not change the live settings")
	}

	if rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, "", asMCP); rec.Code != http.StatusForbidden {
		t.Fatalf("MCP must not apply drafts, got %d", rec.Code)
	}
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/settings", jsonBody(t, before), "application/json", asMCP); rec.Code != http.StatusForbidden {
		t.Fatalf("MCP must not save settings directly, got %d", rec.Code)
	}

	rec = adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	got := b.settings.Get()
	if got.Instructions != "Instruksi baru dari Claude" || len(got.Packages) != 1 || got.Packages[0].Code != "3x" {
		t.Fatalf("apply did not take effect: %+v", got.Packages)
	}
	if got.UpdatedBy != "stage" {
		t.Fatalf("applied by %q", got.UpdatedBy)
	}
	if v := b.drafts.View(); v.Draft != nil {
		t.Fatal("draft must be cleared after apply")
	}

	hist := b.drafts.History(10)
	if len(hist) < 2 || hist[0].Action != "draft_apply" || !hist[0].Restorable || hist[1].Action != "draft_update" || hist[1].Source != sourceMCP {
		t.Fatalf("history: %+v", hist)
	}
	if strings.Contains(adminReq(t, b, http.MethodGet, "/cs-ai/api/history", nil, "").Body.String(), `"before"`) {
		t.Fatal("history API must not return settings snapshots")
	}
}

func TestDraftApplyKeepsOtherAdminEditsAndDetectsConflicts(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	if rec := patchDraft(t, b, map[string]any{"instructions": "dari draf", "pause_minutes": 90}, asMCP); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}

	// An admin edits another field, then the same field, on the page.
	s := b.settings.Get()
	s.FormText = "Form baru admin"
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/settings", jsonBody(t, s), "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	s = b.settings.Get()
	s.PauseMinutes = 45
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/settings", jsonBody(t, s), "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}

	rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "lama jeda") {
		t.Fatalf("want conflict on pause_minutes, got %d %s", rec.Code, rec.Body)
	}
	rec = adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", strings.NewReader(`{"force":true}`), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("forced apply: %d %s", rec.Code, rec.Body)
	}
	got := b.settings.Get()
	if got.Instructions != "dari draf" || got.PauseMinutes != 90 || got.FormText != "Form baru admin" {
		t.Fatalf("apply result: instr=%q pause=%d form=%q", got.Instructions, got.PauseMinutes, got.FormText)
	}
}

func TestDraftPatchRejectsBadInput(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	for name, changes := range map[string]map[string]any{
		"unknown key":   {"hermes_url": "http://x"},
		"bookkeeping":   {"updated_by": "x"},
		"invalid value": {"pause_minutes": 1},
		"nested field":  {"packages": []map[string]any{{"code": "1x", "name": "a", "price": "1", "bogus": true}}},
	} {
		if rec := patchDraft(t, b, changes, asMCP); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: want 422, got %d %s", name, rec.Code, rec.Body)
		}
	}
	if v := b.drafts.View(); v.Draft != nil {
		t.Fatal("a rejected first patch must not leave an empty draft")
	}
}

func draftUpload(t *testing.T, b *Bridge, code string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("code", code)
	_ = mw.WriteField("description", "Saat calon santri minta brosur")
	_ = mw.WriteField("caption", "Brosur")
	fw, _ := mw.CreateFormFile("file", "x.png")
	_, _ = fw.Write(data)
	_ = mw.Close()
	return adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/media", &buf, mw.FormDataContentType(), asMCP)
}

func TestDraftGallery(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	rec := draftUpload(t, b, "brosur", tinyPNG(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	item := decode[MediaItem](t, rec)
	if len(b.settings.Get().Media) != 0 {
		t.Fatal("a draft image must not reach the live gallery")
	}
	if rec := adminReq(t, b, http.MethodGet, "/cs-ai/draft-media/brosur", nil, "", asMCP); rec.Code != http.StatusOK {
		t.Fatalf("draft image: %d", rec.Code)
	}
	if rec := adminReq(t, b, http.MethodGet, "/cs-ai/media/brosur", nil, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("live gallery must not serve a draft image, got %d", rec.Code)
	}

	// Discarding removes the draft-only file.
	if rec := adminReq(t, b, http.MethodDelete, "/cs-ai/api/draft", nil, "", asMCP); rec.Code != http.StatusOK {
		t.Fatalf("discard: %d %s", rec.Code, rec.Body)
	}
	if b.settings.mediaFileExists(item.File) {
		t.Fatal("discard must delete draft-only image files")
	}

	// Upload again and apply.
	item = decode[MediaItem](t, draftUpload(t, b, "brosur", tinyPNG(t)))
	if rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	live, ok := b.settings.Get().MediaByCode("brosur")
	if !ok || live.File != item.File || !b.settings.mediaFileExists(live.File) {
		t.Fatalf("applied image: %+v", live)
	}

	// Deleting through a draft keeps the file until the draft is applied.
	if rec := adminReq(t, b, http.MethodDelete, "/cs-ai/api/draft/media/brosur", nil, "", asMCP); rec.Code != http.StatusOK {
		t.Fatalf("draft delete: %d %s", rec.Code, rec.Body)
	}
	if _, ok := b.settings.Get().MediaByCode("brosur"); !ok || !b.settings.mediaFileExists(live.File) {
		t.Fatal("live image must stay until the draft is applied")
	}
	if rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("apply delete: %d %s", rec.Code, rec.Body)
	}
	if _, ok := b.settings.Get().MediaByCode("brosur"); ok || b.settings.mediaFileExists(live.File) {
		t.Fatal("applied delete must remove the image and its file")
	}

	// MCP cannot touch the live gallery directly.
	if rec := adminReq(t, b, http.MethodDelete, "/cs-ai/api/media/x", nil, "", asMCP); rec.Code != http.StatusForbidden {
		t.Fatalf("MCP live delete: %d", rec.Code)
	}
}

func TestHistoryRestoreGoesThroughDraft(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	original := b.settings.Get().Instructions
	patchDraft(t, b, map[string]any{"instructions": "versi baru"}, asMCP)
	adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, "")

	entry := b.drafts.History(1)[0]
	rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/history/"+entry.ID+"/restore", nil, "", asMCP)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	if b.settings.Get().Instructions != "versi baru" {
		t.Fatal("restore must only create a draft")
	}
	if rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/history/"+entry.ID+"/restore", nil, "", asMCP); rec.Code != http.StatusConflict {
		t.Fatalf("second restore while a draft exists: %d", rec.Code)
	}
	adminReq(t, b, http.MethodPost, "/cs-ai/api/draft/apply", nil, "")
	if b.settings.Get().Instructions != original {
		t.Fatal("applied restore must bring the old instructions back")
	}
}

func TestDraftsPersist(t *testing.T) {
	dir := t.TempDir()
	settings, err := LoadSettings(filepath.Join(dir, "settings.json"), filepath.Join(dir, "media"), defaultSettings(draftConfig()))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "drafts.json")
	ds, err := LoadDrafts(path, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Patch(map[string]json.RawMessage{"typing": json.RawMessage("false")}, "uji", "Claude", sourceMCP, settings.Get().UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	again, err := LoadDrafts(path, settings)
	if err != nil {
		t.Fatal(err)
	}
	if v := again.View(); v.Draft == nil || len(v.Fields) != 1 || v.Fields[0] != "typing" {
		t.Fatalf("reloaded draft: %+v", v)
	}
}

func TestMCPLessonsStayDrafts(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	b.learning = &LearningStore{}
	lesson := map[string]any{"title": "Tanya jadwal", "when": "Calon santri tanya jadwal", "response": "Tawarkan slot", "status": "active"}
	rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/learning/lessons", jsonBody(t, lesson), "application/json", asMCP)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	saved := decode[Lesson](t, rec)
	if saved.Status != "draft" || saved.Source != sourceMCP {
		t.Fatalf("MCP lesson must be a draft: %+v", saved)
	}
	if len(b.learning.ActiveLessons()) != 0 {
		t.Fatal("MCP lesson must not be active")
	}

	// An admin activates it; MCP can no longer change it.
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/learning/lessons/"+saved.ID, jsonBody(t, lesson), "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("admin activate: %d", rec.Code)
	}
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/learning/lessons/"+saved.ID, jsonBody(t, lesson), "application/json", asMCP); rec.Code != http.StatusConflict {
		t.Fatalf("MCP edit of active lesson: %d", rec.Code)
	}
	if rec := adminReq(t, b, http.MethodDelete, "/cs-ai/api/learning/lessons/"+saved.ID, nil, "", asMCP); rec.Code != http.StatusForbidden {
		t.Fatalf("MCP delete lesson: %d", rec.Code)
	}
	if h := b.drafts.History(5); len(h) == 0 || h[0].Action != "lesson_save" {
		t.Fatalf("lesson history: %+v", h)
	}
}
