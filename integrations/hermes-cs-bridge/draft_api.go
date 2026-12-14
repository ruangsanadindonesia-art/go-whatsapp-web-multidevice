package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// Draft and history endpoints of /cs-ai. See draft.go.

func (b *Bridge) apiGetDraft(w http.ResponseWriter, _ *http.Request) {
	jsonOut(w, http.StatusOK, b.drafts.View())
}

type draftPatch struct {
	Changes map[string]json.RawMessage `json:"changes"`
	Note    string                     `json:"note"`
}

func (b *Bridge) apiPatchDraft(w http.ResponseWriter, r *http.Request) {
	var in draftPatch
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		jsonErr(w, http.StatusBadRequest, "format data tidak valid: "+err.Error())
		return
	}
	view, err := b.drafts.Patch(in.Changes, in.Note, adminUser(r), requestSource(r), b.now())
	if err != nil {
		jsonErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	b.log.Info("settings draft updated", "by", adminUser(r), "source", requestSource(r), "fields", view.Fields)
	jsonOut(w, http.StatusOK, view)
}

func (b *Bridge) apiDiscardDraft(w http.ResponseWriter, r *http.Request) {
	if err := b.drafts.Discard(adminUser(r), requestSource(r), b.now()); err != nil {
		jsonErr(w, http.StatusNotFound, err.Error())
		return
	}
	b.log.Info("settings draft discarded", "by", adminUser(r), "source", requestSource(r))
	jsonOut(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (b *Bridge) apiApplyDraft(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Force bool `json:"force"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			jsonErr(w, http.StatusBadRequest, "format data tidak valid")
			return
		}
	}
	saved, summary, err := b.drafts.Apply(in.Force, adminUser(r), b.now())
	var conflict *ConflictError
	switch {
	case errors.As(err, &conflict):
		jsonOut(w, http.StatusConflict, map[string]any{"error": err.Error(), "conflicts": conflict.Fields})
	case errors.Is(err, errNoDraft):
		jsonErr(w, http.StatusNotFound, err.Error())
	case err != nil:
		jsonErr(w, http.StatusUnprocessableEntity, err.Error())
	default:
		b.log.Info("settings draft applied", "by", adminUser(r), "changes", len(summary))
		jsonOut(w, http.StatusOK, map[string]any{"settings": saved, "changes": summary})
	}
}

func (b *Bridge) apiDraftUploadMedia(w http.ResponseWriter, r *http.Request) {
	item, data, ok := b.parseMediaUpload(w, r)
	if !ok {
		return
	}
	saved, err := b.drafts.AddMedia(item, data, adminUser(r), requestSource(r), b.now())
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "gagal menyimpan: "+err.Error())
		return
	}
	b.log.Info("image added to settings draft", "code", saved.Code, "bytes", len(data), "by", adminUser(r), "source", requestSource(r))
	jsonOut(w, http.StatusOK, saved)
}

func (b *Bridge) apiDraftDeleteMedia(w http.ResponseWriter, r *http.Request) {
	err := b.drafts.DeleteMedia(r.PathValue("code"), adminUser(r), requestSource(r), b.now())
	switch {
	case errors.Is(err, errNotFound):
		jsonErr(w, http.StatusNotFound, "gambar tidak ditemukan")
	case err != nil:
		jsonErr(w, http.StatusInternalServerError, err.Error())
	default:
		jsonOut(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func (b *Bridge) apiServeDraftMedia(w http.ResponseWriter, r *http.Request) {
	m, ok := b.drafts.DraftMedia(r.PathValue("code"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", m.ContentType)
	http.ServeFile(w, r, b.settings.MediaPath(m))
}

// apiDraftPromptPreview shows the prompt the AI would get once the draft is
// applied.
func (b *Bridge) apiDraftPromptPreview(w http.ResponseWriter, r *http.Request) {
	s, ok := b.drafts.DraftSettings()
	if !ok {
		jsonErr(w, http.StatusNotFound, errNoDraft.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	jadwal, _, jadwalOK := b.jadwalList()
	extra := promptExtra{lessons: b.learning.ActiveLessons()}
	if src := r.URL.Query().Get("source"); src == "ctwa" || src == "lpwa" {
		extra.leadSource = &LeadSourceInfo{Source: src, AdTitle: "Contoh judul iklan", At: b.now()}
	}
	_, _ = io.WriteString(w, buildSystemPromptFull(s, "Contoh Nama", b.now(), false, nil, jadwal, jadwalOK, extra))
}

func (b *Bridge) apiHistory(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > maxHistory {
		limit = 50
	}
	jsonOut(w, http.StatusOK, map[string]any{"history": b.drafts.History(limit)})
}

func (b *Bridge) apiRestoreHistory(w http.ResponseWriter, r *http.Request) {
	view, err := b.drafts.RestoreToDraft(r.PathValue("id"), adminUser(r), requestSource(r), b.now())
	switch {
	case errors.Is(err, errNotFound):
		jsonErr(w, http.StatusNotFound, "riwayat tidak ditemukan")
	case errors.Is(err, errDraftExists):
		jsonErr(w, http.StatusConflict, err.Error())
	case err != nil:
		jsonErr(w, http.StatusUnprocessableEntity, err.Error())
	default:
		b.log.Info("history restored to draft", "id", r.PathValue("id"), "by", adminUser(r), "source", requestSource(r))
		jsonOut(w, http.StatusOK, view)
	}
}
