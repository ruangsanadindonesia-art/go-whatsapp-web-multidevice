package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Package is one paid option the AI can offer and bill for.
type Package struct {
	Code   string `json:"code"`   // used in [[REKENING:<code>]]
	Name   string `json:"name"`   // e.g. "1× sepekan"
	Price  string `json:"price"`  // e.g. "Rp149.000"; for two-tier packages: the first month
	// PriceNext is the monthly price from the second month on (empty = same as
	// Price). Payment info ([[REKENING]]) always bills Price.
	PriceNext string `json:"price_next,omitempty"`
	Detail    string `json:"detail"` // e.g. "4 pertemuan/bulan"
}

// LeadSourceRule tells the AI how to treat leads from one acquisition channel.
type LeadSourceRule struct {
	EducateFirst bool   `json:"educate_first"` // educate before sending [[FORM]]
	MinTurns     int    `json:"min_turns"`     // AI replies with education before the form
	Guidance     string `json:"guidance"`      // extra instructions for this channel
}

// LeadSourceSettings: CTWA leads are recognised by the ad referral WhatsApp
// attaches to their first message; LPWA leads (landing page → WhatsApp) by a
// prefilled text the landing page puts in the chat.
type LeadSourceSettings struct {
	CTWA         LeadSourceRule `json:"ctwa"`
	LPWA         LeadSourceRule `json:"lpwa"`
	Other        LeadSourceRule `json:"other"`
	LPWATriggers []string       `json:"lpwa_triggers"`
}

func defaultLeadSources() LeadSourceSettings {
	return LeadSourceSettings{
		CTWA: LeadSourceRule{EducateFirst: true, MinTurns: 2,
			Guidance: "Lead hanya melihat materi iklan singkat (gambar/video). Bangun pemahaman dulu: tanyakan konteksnya, sampaikan Big Why, manfaat, dan cara belajar program yang relevan sebelum mengajak mendaftar."},
		LPWA: LeadSourceRule{EducateFirst: false, MinTurns: 0,
			Guidance: "Lead sudah membaca landing page. Tidak perlu mengulang edukasi panjang; konfirmasi kebutuhan, jawab pertanyaan, lalu bantu pendaftaran."},
		Other:        LeadSourceRule{EducateFirst: false, MinTurns: 0},
		LPWATriggers: []string{},
	}
}

// LearningSettings controls how the AI learns from human admin replies.
type LearningSettings struct {
	Capture     bool `json:"capture"`      // record admin replies as learning cases
	AutoAnalyze bool `json:"auto_analyze"` // draft lessons automatically
	AutoAfter   int  `json:"auto_after"`   // number of new cases that triggers a draft run
}

func defaultLearning() LearningSettings {
	return LearningSettings{Capture: true, AutoAnalyze: true, AutoAfter: 10}
}

// MediaItem is an image the AI may send with [[GAMBAR:<code>]].
type MediaItem struct {
	Code        string    `json:"code"`
	Description string    `json:"description"` // when the AI should send it
	Caption     string    `json:"caption"`
	File        string    `json:"file"` // file name inside the media dir
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	UploadedAt  time.Time `json:"uploaded_at"`
}

// ProductKnowledge is a reviewed source of truth for a learning program.
// Disabled entries are drafts and are not added to the AI context.
type ProductKnowledge struct {
	Code         string   `json:"code"`
	Name         string   `json:"name"`
	Audience     string   `json:"audience"`
	Needs        string   `json:"needs"`
	BigWhy       string   `json:"big_why"`
	Benefits     string   `json:"benefits"`
	Method       string   `json:"method"`
	Evidence     string   `json:"evidence"`
	Limitations  string   `json:"limitations"`
	PackageCodes []string `json:"package_codes"`
	Enabled      bool     `json:"enabled"`
}

// First-run content is intentionally unpublished pending product-owner review.
func defaultProductKnowledgeDrafts() []ProductKnowledge {
	return []ProductKnowledge{{
		Code: "tahsin-reguler",
		Name: "Tahsin Reguler",
		Audience: "Calon santri yang ingin mulai dari dasar atau memperbaiki makhraj dan tajwid. Kelas ikhwan dan akhwat dipisah.",
		Needs: "Belum lancar, masih ragu pada makhraj/tajwid, atau butuh koreksi langsung. Pilih hanya situasi yang benar-benar disampaikan calon santri.",
		BigWhy: "Al-Qur'an dibaca dalam keseharian, termasuk Al-Fatihah dalam salat. Memperbaiki bacaan adalah ikhtiar agar semakin teliti membaca, tanpa menghakimi kemampuan seseorang atau menetapkan hukum salatnya.",
		Benefits: "Mendapat koreksi bacaan langsung, mengenali bagian yang perlu dilatih, dan belajar bertahap sesuai level.",
		Method: "Kelas live melalui Zoom; guru menyimak dan memberi koreksi bertahap. Materi terstruktur dari makhraj menuju tajwid. Jadwal pasti dan penempatan kelas oleh admin.",
		Evidence: "Fakta pada instruksi CS: Zoom live, koreksi langsung oleh guru, penyesuaian level, dan kelas ikhwan/akhwat terpisah. Belum ada testimoni atau angka capaian terverifikasi.",
		Limitations: "Tidak menjamin cepat lancar atau hasil tertentu. Slot, jadwal pasti, profil guru, dan jumlah peserta kelas tertentu dikonfirmasi admin.",
		PackageCodes: []string{"1x", "2x"},
		Enabled: false,
	}}
}

// Settings is everything an admin can change from the /cs-ai page. Secrets and
// addresses stay in the environment and are never exposed here.
type Settings struct {
	Enabled          bool        `json:"enabled"`
	AdminNumbers     []string    `json:"admin_numbers"`
	PauseMinutes     int         `json:"pause_minutes"`
	DebounceMillis   int         `json:"debounce_ms"`
	RateLimitPerHour int         `json:"rate_limit_per_hour"`
	Typing           bool        `json:"typing"`
	Packages         []Package   `json:"packages"`
	ProductKnowledge []ProductKnowledge `json:"product_knowledge"`
	PaymentText      string      `json:"payment_text"` // {PAKET} and {NOMINAL} are filled in
	FormText         string      `json:"form_text"`
	HandoffMessage   string      `json:"handoff_message"`
	FallbackMessage  string      `json:"fallback_message"`
	RateLimitMessage string      `json:"rate_limit_message"`
	Instructions     string      `json:"instructions"`
	Media            []MediaItem `json:"media"`
	LeadSources      LeadSourceSettings `json:"lead_sources"`
	Learning         LearningSettings   `json:"learning"`
	UpdatedAt        time.Time   `json:"updated_at"`
	UpdatedBy        string      `json:"updated_by"`
}

func (s Settings) PauseDuration() time.Duration { return time.Duration(s.PauseMinutes) * time.Minute }
func (s Settings) Debounce() time.Duration      { return time.Duration(s.DebounceMillis) * time.Millisecond }

func (s Settings) Package(code string) (Package, bool) {
	for _, p := range s.Packages {
		if strings.EqualFold(p.Code, code) {
			return p, true
		}
	}
	return Package{}, false
}

func (s Settings) MediaByCode(code string) (MediaItem, bool) {
	for _, m := range s.Media {
		if strings.EqualFold(m.Code, code) {
			return m, true
		}
	}
	return MediaItem{}, false
}

const defaultPaymentText = `💳 *Info Pembayaran Pendaftaran*

Paket: *{PAKET}*
Nominal: *{NOMINAL}*

🏦 *Bank Muamalat*
No. Rek: *1110012352*
Atas Nama: *Ruang Sanad Indonesia*

Setelah transfer, mohon kirimkan *foto/screenshot bukti transfer* di chat ini ya, Kak 🙏🏻
Mohon transfer hanya ke rekening resmi di atas.`

const defaultFormText = `Untuk melanjutkan pendaftaran silahkan isi list di bawah ini yaa 📝

* Nama:
* Usia:
* Domisili:
* Ikhwan/Akhwat:
* Pilihan kelas (1× / 2× sepekan):
* Waktu belajar (pagi/siang/malam):
* Apakah sebelumnya pernah belajar Tahsin/Makhorijul Huruf:
* Jika iya/pernah, belajar dimana? :

Syukron 🙏🏻😊`

// defaultSettings seeds the first settings.json from the environment.
func defaultSettings(c Config) Settings {
	return Settings{
		Enabled:          true,
		AdminNumbers:     append([]string(nil), c.AdminNumbers...),
		PauseMinutes:     int(c.PauseDuration / time.Minute),
		DebounceMillis:   int(c.Debounce / time.Millisecond),
		RateLimitPerHour: c.RateLimitPerHr,
		Typing:           c.Typing,
		Packages: []Package{
			{Code: "1x", Name: "1× sepekan", Price: "Rp149.000", Detail: "per bulan, 4 pertemuan"},
			{Code: "2x", Name: "2× sepekan", Price: "Rp199.000", Detail: "per bulan, 8 pertemuan"},
		},
		ProductKnowledge: defaultProductKnowledgeDrafts(),
		PaymentText:      defaultPaymentText,
		FormText:         defaultFormText,
		HandoffMessage:   c.HandoffMessage,
		FallbackMessage:  c.FallbackMessage,
		RateLimitMessage: c.RateLimitMessage,
		Instructions:     c.SystemPrompt,
		Media:            []MediaItem{},
		LeadSources:      defaultLeadSources(),
		Learning:         defaultLearning(),
	}
}

var codeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Validate normalises s in place and rejects values that would break the bridge.
func (s *Settings) Validate() error {
	var errs []string
	add := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	var admins []string
	seen := map[string]bool{}
	for _, n := range s.AdminNumbers {
		d := normalizePhone(n)
		if d == "" {
			continue
		}
		if len(d) < 9 || len(d) > 15 {
			add("nomor admin %q tidak valid", n)
			continue
		}
		if !seen[d] {
			seen[d] = true
			admins = append(admins, d)
		}
	}
	s.AdminNumbers = admins
	if len(admins) == 0 {
		add("isi minimal satu nomor admin untuk menerima pengalihan")
	}
	if s.PauseMinutes < 5 || s.PauseMinutes > 7*24*60 {
		add("lama jeda harus 5 menit sampai 7 hari")
	}
	if s.DebounceMillis < 0 || s.DebounceMillis > 60000 {
		add("jeda penggabungan pesan harus 0–60 detik")
	}
	if s.RateLimitPerHour < 0 || s.RateLimitPerHour > 1000 {
		add("batas pesan per jam harus 0–1000")
	}

	codes := map[string]bool{}
	for i := range s.Packages {
		p := &s.Packages[i]
		p.Code = strings.ToLower(strings.TrimSpace(p.Code))
		p.Name, p.Price, p.Detail = strings.TrimSpace(p.Name), strings.TrimSpace(p.Price), strings.TrimSpace(p.Detail)
		p.PriceNext = strings.TrimSpace(p.PriceNext)
		if strings.EqualFold(p.PriceNext, p.Price) {
			p.PriceNext = ""
		}
		switch {
		case !codeRe.MatchString(p.Code):
			add("kode paket %q hanya boleh huruf kecil, angka, - atau _", p.Code)
		case codes[p.Code]:
			add("kode paket %q dipakai dua kali", p.Code)
		case p.Name == "" || p.Price == "":
			add("paket %q harus punya nama dan harga", p.Code)
		case len([]rune(p.Name)) > 120 || len([]rune(p.Price)) > 60 || len([]rune(p.PriceNext)) > 60 || len([]rune(p.Detail)) > 500:
			add("isian paket %q terlalu panjang", p.Code)
		}
		codes[p.Code] = true
	}
	if len(s.Packages) == 0 {
		add("isi minimal satu paket")
	}

	if len(s.ProductKnowledge) > 30 {
		add("maksimal 30 knowledge produk")
	}
	productCodes := map[string]bool{}
	productChars := 0
	for i := range s.ProductKnowledge {
		p := &s.ProductKnowledge[i]
		p.Code = strings.ToLower(strings.TrimSpace(p.Code))
		p.Name = strings.TrimSpace(p.Name)
		p.Audience = strings.TrimSpace(p.Audience)
		p.Needs = strings.TrimSpace(p.Needs)
		p.BigWhy = strings.TrimSpace(p.BigWhy)
		p.Benefits = strings.TrimSpace(p.Benefits)
		p.Method = strings.TrimSpace(p.Method)
		p.Evidence = strings.TrimSpace(p.Evidence)
		p.Limitations = strings.TrimSpace(p.Limitations)
		if !codeRe.MatchString(p.Code) || productCodes[p.Code] {
			add("kode knowledge produk %q tidak valid atau duplikat", p.Code)
		}
		productCodes[p.Code] = true
		if p.Name == "" {
			add("knowledge produk %q harus punya nama", p.Code)
		}
		if p.Enabled && (p.Audience == "" || p.BigWhy == "" || p.Benefits == "" || p.Method == "") {
			add("knowledge produk aktif %q perlu sasaran, big why, manfaat, dan metode", p.Code)
		}
		for _, field := range []string{p.Name, p.Audience, p.Needs, p.BigWhy, p.Benefits, p.Method, p.Evidence, p.Limitations} {
			n := len([]rune(field))
			productChars += n
			if n > 3000 {
				add("kolom knowledge produk %q maksimal 3000 karakter", p.Code)
			}
		}
		if len(p.PackageCodes) > 10 {
			add("knowledge produk %q maksimal 10 paket", p.Code)
		}
		seenPackages := map[string]bool{}
		for j := range p.PackageCodes {
			ref := strings.ToLower(strings.TrimSpace(p.PackageCodes[j]))
			p.PackageCodes[j] = ref
			// Drafts may reference old package codes without blocking unrelated settings edits.
			if (p.Enabled && !codes[ref]) || seenPackages[ref] {
				add("kode paket %q untuk produk %q tidak ada atau duplikat", ref, p.Code)
			}
			seenPackages[ref] = true
		}
	}
	if productChars > 35000 {
		add("total knowledge produk maksimal 35000 karakter")
	}

	limits := []struct {
		name, val string
		max       int
		required  bool
	}{
		{"teks pembayaran", s.PaymentText, 4000, true},
		{"teks form pendaftaran", s.FormText, 4000, true},
		{"pesan pengalihan", s.HandoffMessage, 1000, true},
		{"pesan cadangan", s.FallbackMessage, 1000, true},
		{"pesan batas pesan", s.RateLimitMessage, 1000, false},
		{"instruksi CS", s.Instructions, 40000, true},
	}
	for _, l := range limits {
		if l.required && strings.TrimSpace(l.val) == "" {
			add("%s tidak boleh kosong", l.name)
		}
		if len([]rune(l.val)) > l.max {
			add("%s maksimal %d karakter", l.name, l.max)
		}
	}
	ls := &s.LeadSources
	for _, r := range []struct {
		name string
		rule *LeadSourceRule
	}{{"CTWA", &ls.CTWA}, {"LPWA", &ls.LPWA}, {"lainnya", &ls.Other}} {
		r.rule.Guidance = strings.TrimSpace(r.rule.Guidance)
		if r.rule.MinTurns < 0 || r.rule.MinTurns > 5 {
			add("minimal giliran edukasi lead %s harus 0–5", r.name)
		}
		if len([]rune(r.rule.Guidance)) > 2000 {
			add("panduan lead %s maksimal 2000 karakter", r.name)
		}
	}
	var triggers []string
	for _, t := range ls.LPWATriggers {
		t = strings.TrimSpace(t)
		switch {
		case t == "":
		case len([]rune(t)) < 4 || len([]rune(t)) > 200:
			add("teks pemicu LPWA %q harus 4–200 karakter", t)
		default:
			triggers = append(triggers, t)
		}
	}
	if len(triggers) > 30 {
		add("maksimal 30 teks pemicu LPWA")
	}
	ls.LPWATriggers = triggers
	if ls.LPWATriggers == nil {
		ls.LPWATriggers = []string{}
	}
	if s.Learning.AutoAfter < 3 || s.Learning.AutoAfter > 100 {
		add("analisis otomatis harus setelah 3–100 kasus baru")
	}

	if !strings.Contains(s.PaymentText, "{NOMINAL}") {
		add("teks pembayaran harus memuat {NOMINAL} supaya nominal paket tercantum")
	}
	for i := range s.Media {
		m := &s.Media[i]
		m.Description, m.Caption = strings.TrimSpace(m.Description), strings.TrimSpace(m.Caption)
		if len([]rune(m.Caption)) > 1000 || len([]rune(m.Description)) > 500 {
			add("keterangan/caption gambar %q terlalu panjang", m.Code)
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// SettingsStore keeps settings in memory and in a JSON file next to state.json.
type SettingsStore struct {
	mu       sync.RWMutex
	path     string
	mediaDir string
	s        Settings
}

func LoadSettings(path, mediaDir string, seed Settings) (*SettingsStore, error) {
	st := &SettingsStore{path: path, mediaDir: mediaDir}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		st.s = seed
		if err := st.s.Validate(); err != nil {
			// A seed without admin numbers is still usable; the page asks for them.
			st.s = seed
		}
		if err := st.saveLocked(); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if st.s.Media == nil {
			st.s.Media = []MediaItem{}
		}
		if !bytes.Contains(b, []byte(`"lead_sources"`)) {
			// Settings saved before lead-source rules: CTWA leads get education first.
			st.s.LeadSources = defaultLeadSources()
		}
		if st.s.LeadSources.LPWATriggers == nil {
			st.s.LeadSources.LPWATriggers = []string{}
		}
		if !bytes.Contains(b, []byte(`"learning"`)) {
			st.s.Learning = defaultLearning()
		}
		if st.s.ProductKnowledge == nil {
			// Settings saved before the knowledge feature receive only a disabled draft.
			st.s.ProductKnowledge = defaultProductKnowledgeDrafts()
			if err := st.saveLocked(); err != nil {
				return nil, err
			}
		}
	}
	if mediaDir != "" {
		if err := os.MkdirAll(mediaDir, 0o700); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// Get returns a copy that callers may read without locking.
func (st *SettingsStore) Get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	c := st.s
	c.AdminNumbers = append([]string(nil), st.s.AdminNumbers...)
	c.Packages = append([]Package(nil), st.s.Packages...)
	c.ProductKnowledge = append([]ProductKnowledge(nil), st.s.ProductKnowledge...)
	for i := range c.ProductKnowledge {
		c.ProductKnowledge[i].PackageCodes = append([]string(nil), st.s.ProductKnowledge[i].PackageCodes...)
	}
	c.Media = append([]MediaItem(nil), st.s.Media...)
	c.LeadSources.LPWATriggers = append([]string{}, st.s.LeadSources.LPWATriggers...)
	return c
}

// Update validates and stores new settings. Media files are managed separately,
// so only the caption/description of existing media is taken from next.
func (st *SettingsStore) Update(next Settings, by string, now time.Time) (Settings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	merged := make([]MediaItem, 0, len(st.s.Media))
	for _, cur := range st.s.Media {
		for _, in := range next.Media {
			if in.Code == cur.Code {
				cur.Caption, cur.Description = in.Caption, in.Description
			}
		}
		merged = append(merged, cur)
	}
	next.Media = merged
	if err := next.Validate(); err != nil {
		return st.s, err
	}
	next.UpdatedAt, next.UpdatedBy = now, by
	prev := st.s
	st.s = next
	if err := st.saveLocked(); err != nil {
		st.s = prev
		return prev, err
	}
	return st.s, nil
}

// PutMedia stores (or replaces) an image under code.
func (st *SettingsStore) PutMedia(item MediaItem, data []byte, by string, now time.Time) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.mediaDir == "" {
		return errors.New("media directory not configured")
	}
	tmp := filepath.Join(st.mediaDir, "."+item.File+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(st.mediaDir, item.File)); err != nil {
		return err
	}
	var oldFile string
	replaced := false
	for i, m := range st.s.Media {
		if m.Code == item.Code {
			oldFile = m.File
			st.s.Media[i] = item
			replaced = true
		}
	}
	if !replaced {
		st.s.Media = append(st.s.Media, item)
	}
	st.s.UpdatedAt, st.s.UpdatedBy = now, by
	if err := st.saveLocked(); err != nil {
		return err
	}
	if oldFile != "" && oldFile != item.File {
		_ = os.Remove(filepath.Join(st.mediaDir, oldFile))
	}
	return nil
}

func (st *SettingsStore) DeleteMedia(code, by string, now time.Time) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	kept := st.s.Media[:0:0]
	var removed *MediaItem
	for _, m := range st.s.Media {
		if m.Code == code {
			m := m
			removed = &m
			continue
		}
		kept = append(kept, m)
	}
	if removed == nil {
		return false, nil
	}
	st.s.Media = kept
	st.s.UpdatedAt, st.s.UpdatedBy = now, by
	if err := st.saveLocked(); err != nil {
		return true, err
	}
	_ = os.Remove(filepath.Join(st.mediaDir, removed.File))
	return true, nil
}

// MediaPath returns the absolute path of an item's file.
func (st *SettingsStore) MediaPath(m MediaItem) string {
	return filepath.Join(st.mediaDir, filepath.Base(m.File))
}

func (st *SettingsStore) saveLocked() error {
	if st.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(st.s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

// Replace validates and stores next as the whole settings, gallery included.
// It is used when a reviewed draft is applied. Image files that no item uses
// any more are deleted.
func (st *SettingsStore) Replace(next Settings, by string, now time.Time) (Settings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if next.Media == nil {
		next.Media = []MediaItem{}
	}
	if err := next.Validate(); err != nil {
		return st.s, err
	}
	next.UpdatedAt, next.UpdatedBy = now, by
	prev := st.s
	st.s = next
	if err := st.saveLocked(); err != nil {
		st.s = prev
		return prev, err
	}
	used := map[string]bool{}
	for _, m := range next.Media {
		used[m.File] = true
	}
	for _, m := range prev.Media {
		if !used[m.File] {
			_ = os.Remove(filepath.Join(st.mediaDir, filepath.Base(m.File)))
		}
	}
	return st.s, nil
}

func (st *SettingsStore) writeMediaFile(name string, data []byte) error {
	if st.mediaDir == "" {
		return errors.New("media directory not configured")
	}
	name = filepath.Base(name)
	tmp := filepath.Join(st.mediaDir, "."+name+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(st.mediaDir, name))
}

func (st *SettingsStore) removeMediaFile(name string) {
	if st.mediaDir == "" || name == "" {
		return
	}
	_ = os.Remove(filepath.Join(st.mediaDir, filepath.Base(name)))
}

func (st *SettingsStore) mediaFileExists(name string) bool {
	if st.mediaDir == "" || name == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(st.mediaDir, filepath.Base(name)))
	return err == nil
}
