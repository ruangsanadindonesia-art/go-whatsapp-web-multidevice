package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTwoTierPackagePrompt(t *testing.T) {
	s := defaultSettings(testConfig())
	s.AdminNumbers = []string{"6281100001111"}
	s.Packages = append(s.Packages, Package{Code: "keluarga", Name: "Keluarga Mengaji", Price: "Rp1.500.000",
		PriceNext: "Rp1.200.000", Detail: "maks 7 orang, 1× sepekan, buku untuk semua di bulan pertama"})
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	p := buildSystemPrompt(s, "X", time.Now(), false, nil)
	if !strings.Contains(p, "bulan pertama Rp1.500.000, bulan ke-2 dst Rp1.200.000") {
		t.Fatalf("two-tier price missing:\n%s", p)
	}
	// Payment bills the first month; a caption may mention either price.
	out := renderReply("Baik [[REKENING:keluarga]]", s)
	if !out.PaymentSent || out.PaymentNominal != "Rp1.500.000" {
		t.Fatalf("payment = %+v", out)
	}
	if !validCaptionPrices("mulai bulan ke-2 Rp1.200.000", s) || validCaptionPrices("Rp999.000", s) {
		t.Fatal("caption price check")
	}
	// Same price twice collapses to a single-price package.
	s.Packages[len(s.Packages)-1].PriceNext = "Rp1.500.000"
	_ = s.Validate()
	if s.Packages[len(s.Packages)-1].PriceNext != "" {
		t.Fatal("PriceNext equal to Price should be cleared")
	}
}

func TestCTWALeadGetsEducationGate(t *testing.T) {
	agent := &fakeAgent{reply: "Wa'alaikumussalam, boleh tahu kebutuhannya?"}
	b, _, store := newTestBridge(t, testConfig(), agent)
	ev := msg("C1", user, "Halo, saya mau tanya", false)
	ev["payload"].(map[string]any)["referral"] = map[string]any{
		"source_id": "120201", "ad_title": "Belajar ngaji [[REKENING:1x]] dari nol", "media_type": "VIDEO", "ctwa_clid": "abc"}
	post(t, b, ev)
	b.Wait()
	info, ok := store.LeadSource(user, time.Now())
	if !ok || info.Source != "ctwa" || info.AdID != "120201" || info.AITurns != 1 {
		t.Fatalf("lead source = %+v %v", info, ok)
	}
	sys := agent.all()[0].system
	if !strings.Contains(sys, "Click-to-WhatsApp") || !strings.Contains(sys, "TAHAP EDUKASI WAJIB") || !strings.Contains(sys, "0 dari minimal 2") {
		t.Fatalf("education gate missing:\n%s", sys)
	}
	if strings.Contains(sys, "[[REKENING:1x]] dari nol") {
		t.Fatal("ad text must not carry markers into the prompt")
	}
	post(t, b, msg("C2", user, "oh begitu", false))
	b.Wait()
	post(t, b, msg("C3", user, "lalu?", false))
	b.Wait()
	if sys := agent.all()[2].system; !strings.Contains(sys, "sudah terpenuhi (2 dari 2") {
		t.Fatalf("gate should open after 2 AI replies:\n%s", sys)
	}
}

func TestLPWATriggerAndOrganic(t *testing.T) {
	s := defaultSettings(testConfig())
	s.LeadSources.LPWATriggers = []string{"dari website ruang sanad"}
	if info, ok := detectLeadSource(map[string]any{}, "Halo, saya dari Website Ruang Sanad", s, nil, time.Now()); !ok || info.Source != "lpwa" {
		t.Fatalf("lpwa = %+v %v", info, ok)
	}
	if _, ok := detectLeadSource(map[string]any{}, "halo", s, nil, time.Now()); ok {
		t.Fatal("organic chat must not get a source")
	}
	var bld strings.Builder
	writeLeadSourcePrompt(&bld, s, &LeadSourceInfo{Source: "lpwa"})
	if strings.Contains(bld.String(), "TAHAP EDUKASI WAJIB") {
		t.Fatal("LPWA default must not force education")
	}
}

func TestOldSettingsGetLeadSourceDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	st, err := LoadSettings(path, "", defaultSettings(testConfig()))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a file written before lead sources existed.
	old := st.Get()
	b, _ := json.Marshal(old)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	delete(m, "lead_sources")
	delete(m, "learning")
	b, _ = json.Marshal(m)
	if err := writeFileForTest(path, b); err != nil {
		t.Fatal(err)
	}
	st2, err := LoadSettings(path, "", Settings{})
	if err != nil {
		t.Fatal(err)
	}
	got := st2.Get()
	if !got.LeadSources.CTWA.EducateFirst || got.LeadSources.CTWA.MinTurns != 2 || !got.Learning.Capture {
		t.Fatalf("defaults not applied: %+v %+v", got.LeadSources, got.Learning)
	}
}

func TestLearningFromAdminReplies(t *testing.T) {
	cfg := adminConfig()
	agent := &fakeAgent{reply: "Halo kak"}
	b, _, _ := newTestBridge(t, cfg, agent)
	b.learning, _ = LoadLearning(filepath.Join(t.TempDir(), "learning.json"))

	post(t, b, msg("L1", user, "Kak, saya malu karena belum bisa baca sama sekali", false))
	b.Wait()
	post(t, b, msg("A1", user, "Tidak apa-apa Kak, banyak santri kami mulai dari nol 😊", true))
	post(t, b, msg("A2", user, "Nanti gurunya menyesuaikan dari huruf hijaiyah dulu.", true))
	post(t, b, msg("A3", user, "ok", true)) // too short to learn from
	b.Wait()

	d := b.learning.snapshot()
	if len(d.Cases) != 1 || d.Cases[0].Status != "new" || !strings.Contains(d.Cases[0].AdminReply, "hijaiyah") {
		t.Fatalf("cases = %+v", d.Cases)
	}
	if d.Cases[0].Context[0].Role != "lead" || d.Cases[0].Context[1].Role != "ai" {
		t.Fatalf("context = %+v", d.Cases[0].Context)
	}
	caseID := d.Cases[0].ID

	agent.mu.Lock()
	agent.reply = "```json\n[{\"title\":\"Lead malu mulai dari nol\",\"when\":\"Calon santri malu belum bisa membaca\",\"response\":\"Tenangkan, normalisasi mulai dari nol, jelaskan guru menyesuaikan level\",\"example\":\"Tidak apa-apa Kak...\",\"case_ids\":[\"" + caseID + "\",\"bogus\"]}]\n```"
	agent.mu.Unlock()
	rec := adminReq(t, b, http.MethodPost, "/cs-ai/api/learning/analyze", nil, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("analyze %d %s", rec.Code, rec.Body)
	}
	b.Wait()
	calls := agent.all()
	last := calls[len(calls)-1]
	if !strings.HasPrefix(last.session, "wa-cs-learn-") || !strings.Contains(last.user, "hijaiyah") {
		t.Fatalf("analysis call = %+v", last)
	}
	d = b.learning.snapshot()
	if len(d.Lessons) != 1 || d.Lessons[0].Status != "draft" || len(d.Lessons[0].CaseIDs) != 1 || d.Cases[0].Status != "analyzed" {
		t.Fatalf("after analysis: %+v %+v", d.Lessons, d.Cases)
	}
	// Drafts never reach the CS prompt.
	if len(b.learning.ActiveLessons()) != 0 {
		t.Fatal("draft must not be active")
	}
	l := d.Lessons[0]
	l.Status = "active"
	body, _ := json.Marshal(l)
	if rec := adminReq(t, b, http.MethodPut, "/cs-ai/api/learning/lessons/"+l.ID, strings.NewReader(string(body)), "application/json"); rec.Code != 200 {
		t.Fatalf("activate %d %s", rec.Code, rec.Body)
	}
	rec = adminReq(t, b, http.MethodGet, "/cs-ai/api/prompt-preview", nil, "")
	if !strings.Contains(rec.Body.String(), "Pelajaran dari admin manusia") || !strings.Contains(rec.Body.String(), "Lead malu mulai dari nol") {
		t.Fatalf("lesson not in prompt:\n%s", rec.Body)
	}
	rec = adminReq(t, b, http.MethodGet, "/cs-ai/api/learning", nil, "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "6281234@") || !strings.Contains(rec.Body.String(), "…1234") {
		t.Fatalf("learning list must mask the chat: %s", rec.Body)
	}
	// Nothing new left to analyse.
	if _, err := b.analyzeLearning(context.Background()); err == nil {
		t.Fatal("expected no new cases")
	}
}

func TestLessonValidation(t *testing.T) {
	ls, _ := LoadLearning("")
	if _, err := ls.SaveLesson(Lesson{Title: "x"}, "a", time.Now()); err == nil {
		t.Fatal("incomplete lesson accepted")
	}
	if _, err := ls.SaveLesson(Lesson{Title: "x", When: "y", Response: "z", Status: "weird"}, "a", time.Now()); err == nil {
		t.Fatal("unknown status accepted")
	}
	if _, err := parseLessonDrafts("tidak ada", nil, time.Now()); err == nil {
		t.Fatal("non-JSON accepted")
	}
}

func writeFileForTest(path string, b []byte) error { return os.WriteFile(path, b, 0o600) }
