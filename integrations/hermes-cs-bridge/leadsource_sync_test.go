package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type staticTriggers []SourceTrigger

func (s staticTriggers) Triggers() ([]SourceTrigger, time.Time, bool) {
	return s, time.Now(), true
}

// A CTWA ad whose message arrives without referral data is recognised from
// its prefilled text, and the AI is told the text is the ad's, not the lead's.
func TestCTWATriggerWithoutReferral(t *testing.T) {
	agent := &fakeAgent{reply: "Wa'alaikumussalam, boleh tahu sudah pernah belajar tahsin?"}
	b, _, store := newTestBridge(t, testConfig(), agent)
	b.triggers = staticTriggers(sanitizeTriggers([]SourceTrigger{
		{Jenis: "ctwa", Teks: "Sepekan Bersama Al-Fatihah melalu WA ini"},
		{Jenis: "lpwa", Teks: "saya ingin daftar Sepekan Bersama Al-Fatihah"},
		{Jenis: "lainnya", Teks: "info dari alumni ruang sanad"},
	}))
	post(t, b, msg("C1", user, "Assalamu'alaikum, saya mau daftar Sepekan Bersama Al-Fatihah melalu WA ini", false))
	b.Wait()
	info, ok := store.LeadSource(user, time.Now())
	if !ok || info.Source != "ctwa" || info.Trigger != "Sepekan Bersama Al-Fatihah melalu WA ini" {
		t.Fatalf("lead source = %+v %v", info, ok)
	}
	sys := agent.all()[0].system
	for _, want := range []string{"Click-to-WhatsApp", "TAHAP EDUKASI WAJIB", "teks bawaan dari iklan/landing page", "bukan teks bawaan iklan/landing page"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, sys)
		}
	}
}

func TestDetectLeadSourceTriggers(t *testing.T) {
	s := defaultSettings(testConfig())
	remote := sanitizeTriggers([]SourceTrigger{
		{Jenis: "ctwa", Teks: "saya ikhwan, ingin info kelas tahsin (IK4)", TeksNormal: "saya ikhwan ingin info kelas tahsin ik4"},
		{Jenis: "lpwa", Teks: "ingin info kelas tahsin"},
		{Jenis: "CTWA", Teks: "ab"}, // too short, dropped
	})
	if len(remote) != 2 || remote[0].Jenis != "ctwa" {
		t.Fatalf("sanitize = %+v", remote)
	}
	now := time.Now()
	// The longest trigger wins, like the Dashboard.
	if info, ok := detectLeadSource(map[string]any{}, "Assalamualaikum, saya ikhwan, ingin info kelas tahsin (IK4)", s, remote, now); !ok || info.Source != "ctwa" {
		t.Fatalf("ik4 = %+v %v", info, ok)
	}
	if info, ok := detectLeadSource(map[string]any{}, "Halo, ingin info kelas tahsin dong", s, remote, now); !ok || info.Source != "lpwa" {
		t.Fatalf("lp = %+v %v", info, ok)
	}
	// Whole words only.
	if _, ok := detectLeadSource(map[string]any{}, "ingin info kelas tahsinnya", s, remote, now); ok {
		t.Fatal("partial word must not match")
	}
	// Referral keeps the ad data and records the matched text.
	p := map[string]any{"referral": map[string]any{"source_id": "99", "ctwa_clid": "x"}}
	if info, ok := detectLeadSource(p, "saya ikhwan, ingin info kelas tahsin (IK4)", s, remote, now); !ok || info.Source != "ctwa" || info.AdID != "99" || info.Trigger == "" {
		t.Fatalf("referral = %+v %v", info, ok)
	}
}

func TestLeadSourceClientRefreshAndCache(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if r.URL.Path != dashboardLeadSourcePath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pemicu": []map[string]string{
			{"jenis": "ctwa", "teks": "Sepekan Bersama Al-Fatihah melalu WA ini", "teks_normal": "sepekan bersama al fatihah melalu wa ini"},
			{"jenis": "x", "teks": "abaikan saya ya kak"},
		}})
	}))
	defer srv.Close()
	cfg := testConfig()
	cfg.DashboardURL, cfg.DashboardToken = srv.URL, "tok"
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	c := NewLeadSourceClient(cfg, discardLogger())
	if _, _, ok := c.Triggers(); ok {
		t.Fatal("no list before the first fetch")
	}
	if err := c.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer tok" {
		t.Fatalf("auth = %q", auth)
	}
	list, _, ok := c.Triggers()
	if !ok || len(list) != 1 || list[0].Jenis != "ctwa" {
		t.Fatalf("list = %+v %v", list, ok)
	}
	// A restart reads the cache while the Dashboard is down.
	srv.Close()
	again := NewLeadSourceClient(cfg, discardLogger())
	if list, _, ok := again.Triggers(); !ok || len(list) != 1 {
		t.Fatalf("cache = %+v %v", list, ok)
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
