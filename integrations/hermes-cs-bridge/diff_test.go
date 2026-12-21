package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const oldInstructions = `# Identitas
Kamu CS Ruang Sanad.

## Program SBF
- Fasilitas: 3 sesi Zoom, PDF materi, rekaman semua sesi.
- Jam: 19.30–21.00 WIB.

### FAQ
- Gratis? Ya.

## Handoff ke admin
- Kalau ditanya harga paket, alihkan.`

const newInstructions = `# Identitas
Kamu CS Ruang Sanad.

## Program SBF
- Fasilitas: 3 sesi Zoom, rekaman hanya Sesi 1.
- Jam: 19.30–21.00 WIB.

### FAQ
- Gratis? Ya.
- Ada rekamannya? Hanya Sesi 1.
- Ada PDF materinya? Tidak.

## Handoff ke admin`

func blockAt(t *testing.T, fd FieldDiff, where string) DiffBlock {
	t.Helper()
	for _, b := range fd.Blocks {
		if strings.Join(b.Where, " › ") == where {
			return b
		}
	}
	t.Fatalf("no block at %q in %+v", where, fd.Blocks)
	return DiffBlock{}
}

func TestDiffInstructionsBySection(t *testing.T) {
	a, b := Settings{Instructions: oldInstructions}, Settings{Instructions: newInstructions}
	d := diffSettings(a, b, diffLinesView)
	if len(d) != 1 || d[0].Key != "instructions" {
		t.Fatalf("fields: %+v", d)
	}
	fd := d[0]
	if len(fd.Blocks) != 3 {
		t.Fatalf("want 3 blocks, got %+v", fd.Blocks)
	}
	changed := blockAt(t, fd, "Instruksi › instruksi CS › Identitas › Program SBF")
	if changed.Kind != "ubah" || changed.Removed[0] != "- Fasilitas: 3 sesi Zoom, PDF materi, rekaman semua sesi." ||
		changed.Added[0] != "- Fasilitas: 3 sesi Zoom, rekaman hanya Sesi 1." {
		t.Fatalf("changed block: %+v", changed)
	}
	added := blockAt(t, fd, "Instruksi › instruksi CS › Identitas › Program SBF › FAQ")
	if added.Kind != "tambah" || len(added.Added) != 2 || len(added.Removed) != 0 {
		t.Fatalf("added block: %+v", added)
	}
	removed := blockAt(t, fd, "Instruksi › instruksi CS › Identitas › Handoff ke admin")
	if removed.Kind != "hapus" || removed.Removed[0] != "- Kalau ditanya harga paket, alihkan." {
		t.Fatalf("removed block: %+v", removed)
	}

	var plus, minus, hunks int
	for _, l := range fd.Lines {
		switch l.Op {
		case "+":
			plus++
		case "-":
			minus++
		case "@":
			hunks++
		}
	}
	if plus != 3 || minus != 2 || hunks == 0 {
		t.Fatalf("full lines: +%d -%d @%d %+v", plus, minus, hunks, fd.Lines)
	}
	// The unchanged first lines are left out of the full comparison.
	if fd.Lines[0].Op != "~" {
		t.Fatalf("want skipped lines first, got %+v", fd.Lines[0])
	}
}

func TestDiffKnowledgeField(t *testing.T) {
	k := ProductKnowledge{Code: "sbf", Name: "SBF", Benefits: "Paham makna Al-Fatihah", Limitations: "Jangan janjikan hafal", Enabled: true}
	a := Settings{ProductKnowledge: []ProductKnowledge{k}}
	k2 := k
	k2.Benefits = "Paham makna Al-Fatihah\nRekaman Sesi 1"
	b := Settings{ProductKnowledge: []ProductKnowledge{k2, {Code: "tahsin", Name: "Tahsin"}}}
	d := diffSettings(a, b, diffLinesView)
	if len(d) != 1 {
		t.Fatalf("fields: %+v", d)
	}
	ben := blockAt(t, d[0], "Knowledge Produk › knowledge produk › sbf › Manfaat")
	if ben.Kind != "tambah" || len(ben.Added) != 1 || ben.Added[0] != "  Rekaman Sesi 1" {
		t.Fatalf("benefits: %+v", ben)
	}
	newItem := blockAt(t, d[0], "Knowledge Produk › knowledge produk › tahsin")
	if newItem.Kind != "tambah" || newItem.Added[0] != "■ tahsin" {
		t.Fatalf("new item: %+v", newItem)
	}
}

func TestDiffScalarAndNoLineChange(t *testing.T) {
	a := Settings{PauseMinutes: 30}
	b := Settings{PauseMinutes: 90}
	d := diffSettings(a, b, diffLinesView)
	if len(d) != 1 || d[0].Blocks[0].Removed[0] != "lama jeda: 30 menit" || d[0].Blocks[0].Added[0] != "lama jeda: 90 menit" {
		t.Fatalf("scalar: %+v", d)
	}
	// Only bookkeeping of an image changed: nothing to show line by line.
	m := MediaItem{Code: "brosur", Description: "x", File: "brosur.jpg", Size: 1}
	m2 := m
	m2.Size = 2
	if d := diffSettings(Settings{Media: []MediaItem{m}}, Settings{Media: []MediaItem{m2}}, diffLinesView); len(d) != 0 {
		t.Fatalf("want no field, got %+v", d)
	}
}

func TestDiffLimits(t *testing.T) {
	var sa, sb strings.Builder
	for i := 0; i < 3000; i++ {
		sa.WriteString("baris lama " + strings.Repeat("a", i%7) + "\n")
		sb.WriteString("baris baru " + strings.Repeat("b", i%5) + "\n")
	}
	start := time.Now()
	d := diffSettings(Settings{Instructions: sa.String()}, Settings{Instructions: sb.String()}, 100)
	if time.Since(start) > 5*time.Second {
		t.Fatal("diff too slow")
	}
	if len(d) != 1 || !d[0].Truncated || len(d[0].Lines) > 103 {
		t.Fatalf("limits: truncated=%v lines=%d", d[0].Truncated, len(d[0].Lines))
	}
	if b := d[0].Blocks[0]; len(b.Added) != diffMaxBlockLines || b.More == 0 {
		t.Fatalf("block cap: %d added, %d more", len(b.Added), b.More)
	}
}

func TestDraftViewAndHistoryCarryDiff(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	s := b.settings.Get()
	s.Instructions = oldInstructions
	if _, err := b.settings.Replace(s, "admin", b.now()); err != nil {
		t.Fatal(err)
	}
	rec := patchDraft(t, b, map[string]any{"instructions": newInstructions}, asMCP)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	view := decode[DraftView](t, rec)
	if len(view.Diff) != 1 || len(view.Diff[0].Blocks) != 3 {
		t.Fatalf("draft diff: %+v", view.Diff)
	}
	if len(view.Draft.Notes) != 1 || view.Draft.Notes[0].Text != "uji" || view.Draft.Notes[0].Source != sourceMCP {
		t.Fatalf("notes: %+v", view.Draft.Notes)
	}
	hist := b.drafts.History(0)
	if len(hist) == 0 || hist[0].Action != "draft_update" || len(hist[0].Diff) != 1 {
		t.Fatalf("history diff: %+v", hist)
	}
	// The JSON keeps the diff for the page.
	raw, _ := json.Marshal(hist[0])
	if !strings.Contains(string(raw), `"diff":[`) {
		t.Fatalf("history json: %s", raw)
	}
}

func TestMCPDraftNeedsNote(t *testing.T) {
	b, _, _ := newTestBridge(t, draftConfig(), &fakeAgent{reply: "x"})
	body := map[string]any{"changes": map[string]any{"pause_minutes": 90}, "note": "  "}
	rec := adminReq(t, b, http.MethodPatch, "/cs-ai/api/draft", jsonBody(t, body), "application/json", asMCP)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "catatan wajib") {
		t.Fatalf("mcp without note: %d %s", rec.Code, rec.Body)
	}
	if v := b.drafts.View(); v.Draft != nil {
		t.Fatal("a rejected patch must not start a draft")
	}
	// An admin on the page may change the draft without a note.
	rec = adminReq(t, b, http.MethodPatch, "/cs-ai/api/draft", jsonBody(t, body), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin without note: %d %s", rec.Code, rec.Body)
	}
}

func TestHistoryKeepsDiffOnNewestOnly(t *testing.T) {
	ds := &DraftStore{}
	for i := 0; i < maxHistoryDiffs+5; i++ {
		ds.logLocked(HistoryEntry{Action: "x", Diff: []FieldDiff{{Key: "typing"}}})
	}
	with := 0
	for _, h := range ds.d.History {
		if len(h.Diff) > 0 {
			with++
		}
	}
	if with != maxHistoryDiffs || len(ds.d.History[0].Diff) != 0 {
		t.Fatalf("kept %d diffs", with)
	}
}
