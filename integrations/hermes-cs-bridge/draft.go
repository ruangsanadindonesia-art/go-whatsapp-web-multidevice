package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Drafts and change history for the /cs-ai settings.
//
// Changes made through the GOWA MCP tools (Claude) never reach the live
// settings directly: they collect in one draft that an admin reviews and
// applies (or discards) on the /cs-ai page. Every live change, and every MCP
// action, is written to a history log. A history entry that replaced live
// settings keeps the settings from before it, so an admin can bring them back
// (as a new draft, applied like any other).

const (
	maxHistory          = 200
	maxHistorySnapshots = 30
	// Only the newest entries keep their line comparison, to keep the file small.
	maxHistoryDiffs = 50
	maxDraftNotes   = 20
	sourceAdmin     = "admin"
	sourceMCP       = "mcp"
)

// Draft is a pending change set. Base is the live settings when the draft was
// started; only the fields that differ between Base and Settings are applied,
// so admin edits made meanwhile to other fields survive.
type Draft struct {
	Base      Settings  `json:"base"`
	Settings  Settings  `json:"settings"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	By        string    `json:"by"`
	Source    string    `json:"source"`
	Note      string    `json:"note,omitempty"`
	// Notes are the notes of every update of the draft, oldest first; Note is
	// the newest.
	Notes []DraftNote `json:"notes,omitempty"`
}

// DraftNote is the note an update of the draft came with.
type DraftNote struct {
	At     time.Time `json:"at"`
	By     string    `json:"by"`
	Source string    `json:"source"`
	Text   string    `json:"text"`
}

// errNoteRequired is returned when Claude (MCP) changes the draft without
// saying what it changed and why.
var errNoteRequired = errors.New("catatan wajib diisi: tulis singkat apa yang ditambah/diubah dan alasannya")

// HistoryEntry is one change. Before is set when the entry replaced live
// settings; such an entry can be restored.
type HistoryEntry struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	By      string    `json:"by"`
	Source  string    `json:"source"`
	Action  string    `json:"action"`
	Summary []string  `json:"summary"`
	Note    string    `json:"note,omitempty"`
	Before  *Settings `json:"before,omitempty"`
	// Diff is the line comparison of the change (newest entries only).
	Diff []FieldDiff `json:"diff,omitempty"`
}

type draftData struct {
	Draft   *Draft         `json:"draft"`
	History []HistoryEntry `json:"history"`
}

// DraftStore persists the draft and the history in one JSON file.
type DraftStore struct {
	mu       sync.Mutex
	path     string
	settings *SettingsStore
	d        draftData
}

var (
	errNoDraft     = errors.New("belum ada draf")
	errDraftExists = errors.New("masih ada draf yang belum diterapkan; terapkan atau buang dulu")
)

// ConflictError lists fields that an admin changed after the draft was made.
type ConflictError struct{ Fields []string }

func (e *ConflictError) Error() string {
	return "bagian ini sudah diubah admin setelah draf dibuat: " + strings.Join(e.Fields, ", ")
}

func LoadDrafts(path string, settings *SettingsStore) (*DraftStore, error) {
	ds := &DraftStore{path: path, settings: settings}
	if path == "" {
		return ds, nil
	}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ds, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(b, &ds.d); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return ds, nil
}

func (ds *DraftStore) saveLocked() error {
	if ds.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(ds.d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(ds.path), 0o700); err != nil {
		return err
	}
	tmp := ds.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ds.path)
}

// cloneSettings deep-copies s through JSON, so Validate on the copy cannot
// touch slices shared with the original.
func cloneSettings(s Settings) Settings {
	b, _ := json.Marshal(s)
	var c Settings
	_ = json.Unmarshal(b, &c)
	if c.Media == nil {
		c.Media = []MediaItem{}
	}
	return c
}

// normalized returns s as Validate would store it, ignoring validation errors.
func normalized(s Settings) Settings {
	c := cloneSettings(s)
	_ = c.Validate()
	return c
}

// settingsFields maps every editable top-level JSON key to its value. The
// bookkeeping fields are left out.
func settingsFields(s Settings) map[string]json.RawMessage {
	b, _ := json.Marshal(s)
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &m)
	delete(m, "updated_at")
	delete(m, "updated_by")
	return m
}

// changedFields returns the keys whose values differ between a and b.
func changedFields(a, b Settings) []string {
	fa, fb := settingsFields(a), settingsFields(b)
	var out []string
	for k, va := range fa {
		if !bytes.Equal(va, fb[k]) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// fieldTab names the /cs-ai tab a settings key lives on.
var fieldTab = map[string]string{
	"packages": "Paket & Pembayaran", "payment_text": "Paket & Pembayaran", "form_text": "Paket & Pembayaran",
	"product_knowledge": "Knowledge Produk",
	"lead_sources":      "Sumber Lead",
	"learning":          "Belajar dari Admin",
	"instructions":      "Instruksi",
	"media":             "Galeri Gambar",
	"enabled":           "Status", "admin_numbers": "Operasional", "pause_minutes": "Operasional",
	"debounce_ms": "Operasional", "rate_limit_per_hour": "Operasional", "typing": "Operasional",
	"handoff_message": "Operasional", "fallback_message": "Operasional", "rate_limit_message": "Operasional",
}

var fieldLabel = map[string]string{
	"packages": "paket & harga", "payment_text": "teks info pembayaran", "form_text": "teks form pendaftaran",
	"product_knowledge": "knowledge produk", "lead_sources": "aturan sumber lead", "learning": "pengaturan belajar",
	"instructions": "instruksi CS", "media": "galeri", "enabled": "CS AI aktif", "admin_numbers": "nomor admin",
	"pause_minutes": "lama jeda", "debounce_ms": "gabungkan pesan beruntun", "rate_limit_per_hour": "batas pesan per jam",
	"typing": "tampilkan mengetik", "handoff_message": "pesan pengalihan", "fallback_message": "pesan cadangan",
	"rate_limit_message": "pesan batas pesan",
}

func fieldName(k string) string {
	if t, ok := fieldTab[k]; ok {
		return t + " › " + fieldLabel[k]
	}
	return k
}

func onOff(v bool) string {
	if v {
		return "aktif"
	}
	return "mati"
}

// describeChanges explains in Indonesian what changes from a to b.
func describeChanges(a, b Settings) []string {
	var out []string
	for _, k := range changedFields(a, b) {
		name := fieldName(k)
		switch k {
		case "packages":
			out = append(out, listChanges(name, packageIndex(a.Packages), packageIndex(b.Packages))...)
		case "product_knowledge":
			out = append(out, listChanges(name, knowledgeIndex(a.ProductKnowledge), knowledgeIndex(b.ProductKnowledge))...)
		case "media":
			out = append(out, listChanges(name, mediaIndex(a.Media), mediaIndex(b.Media))...)
		case "enabled":
			out = append(out, fmt.Sprintf("%s: %s → %s", name, onOff(a.Enabled), onOff(b.Enabled)))
		case "typing":
			out = append(out, fmt.Sprintf("%s: %s → %s", name, onOff(a.Typing), onOff(b.Typing)))
		case "pause_minutes":
			out = append(out, fmt.Sprintf("%s: %d → %d menit", name, a.PauseMinutes, b.PauseMinutes))
		case "debounce_ms":
			out = append(out, fmt.Sprintf("%s: %d → %d ms", name, a.DebounceMillis, b.DebounceMillis))
		case "rate_limit_per_hour":
			out = append(out, fmt.Sprintf("%s: %d → %d", name, a.RateLimitPerHour, b.RateLimitPerHour))
		case "admin_numbers":
			out = append(out, fmt.Sprintf("%s: %d → %d nomor", name, len(a.AdminNumbers), len(b.AdminNumbers)))
		case "instructions", "payment_text", "form_text", "handoff_message", "fallback_message", "rate_limit_message":
			fa, fb := settingsFields(a)[k], settingsFields(b)[k]
			var sa, sb string
			_ = json.Unmarshal(fa, &sa)
			_ = json.Unmarshal(fb, &sb)
			out = append(out, fmt.Sprintf("%s diubah (%d → %d karakter)", name, len([]rune(sa)), len([]rune(sb))))
		default:
			out = append(out, name+" diubah")
		}
	}
	return out
}

func packageIndex(list []Package) map[string]string {
	m := map[string]string{}
	for _, p := range list {
		b, _ := json.Marshal(p)
		m[p.Code] = string(b)
	}
	return m
}

func knowledgeIndex(list []ProductKnowledge) map[string]string {
	m := map[string]string{}
	for _, p := range list {
		b, _ := json.Marshal(p)
		m[p.Code] = string(b)
	}
	return m
}

func mediaIndex(list []MediaItem) map[string]string {
	m := map[string]string{}
	for _, it := range list {
		m[it.Code] = it.File + "|" + it.Description + "|" + it.Caption
	}
	return m
}

func listChanges(name string, a, b map[string]string) []string {
	var added, removed, changed []string
	for code, vb := range b {
		va, ok := a[code]
		switch {
		case !ok:
			added = append(added, code)
		case va != vb:
			changed = append(changed, code)
		}
	}
	for code := range a {
		if _, ok := b[code]; !ok {
			removed = append(removed, code)
		}
	}
	var out []string
	for _, x := range []struct {
		verb  string
		codes []string
	}{{"tambah", added}, {"ubah", changed}, {"hapus", removed}} {
		if len(x.codes) > 0 {
			sort.Strings(x.codes)
			out = append(out, fmt.Sprintf("%s: %s %s", name, x.verb, strings.Join(x.codes, ", ")))
		}
	}
	if len(out) == 0 {
		out = append(out, name+": urutan diubah")
	}
	return out
}

// DraftView is what the API returns about the current draft.
type DraftView struct {
	Draft     *Draft   `json:"draft"`
	Changes   []string `json:"changes"`
	Fields    []string `json:"fields"`
	Conflicts []string `json:"conflicts"`
	// Diff compares the live settings with the draft, line by line.
	Diff []FieldDiff `json:"diff"`
}

func (ds *DraftStore) viewLocked() DraftView {
	v := DraftView{Changes: []string{}, Fields: []string{}, Conflicts: []string{}, Diff: []FieldDiff{}}
	if ds.d.Draft == nil {
		return v
	}
	d := *ds.d.Draft
	v.Draft = &d
	live := normalized(ds.settings.Get())
	if c := describeChanges(live, d.Settings); c != nil {
		v.Changes = c
	}
	if f := changedFields(d.Base, d.Settings); f != nil {
		v.Fields = f
	}
	if c := ds.conflictsLocked(live); c != nil {
		v.Conflicts = c
	}
	v.Diff = diffSettings(live, d.Settings, diffLinesView)
	return v
}

// View returns the current draft (nil Draft when there is none).
func (ds *DraftStore) View() DraftView {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.viewLocked()
}

// conflictsLocked lists fields changed both in the draft and, since the draft
// started, in the live settings.
func (ds *DraftStore) conflictsLocked(live Settings) []string {
	d := ds.d.Draft
	fb, fd, fl := settingsFields(d.Base), settingsFields(d.Settings), settingsFields(live)
	var out []string
	for k, vd := range fd {
		if !bytes.Equal(vd, fb[k]) && !bytes.Equal(fl[k], fb[k]) && !bytes.Equal(fl[k], vd) {
			out = append(out, fieldName(k))
		}
	}
	sort.Strings(out)
	return out
}

func (ds *DraftStore) startLocked(by, source string, now time.Time) *Draft {
	if ds.d.Draft == nil {
		live := normalized(ds.settings.Get())
		ds.d.Draft = &Draft{Base: live, Settings: cloneSettings(live), CreatedAt: now, By: by, Source: source}
	}
	return ds.d.Draft
}

func (ds *DraftStore) logLocked(e HistoryEntry) {
	e.ID = newID()
	if e.Summary == nil {
		e.Summary = []string{}
	}
	ds.d.History = append(ds.d.History, e)
	if n := len(ds.d.History) - maxHistory; n > 0 {
		ds.d.History = append([]HistoryEntry(nil), ds.d.History[n:]...)
	}
	// Keep the settings snapshot only on the newest entries; older entries
	// stay as a log but can no longer be restored.
	kept, diffs := 0, 0
	for i := len(ds.d.History) - 1; i >= 0; i-- {
		h := &ds.d.History[i]
		if len(h.Diff) > 0 {
			if diffs++; diffs > maxHistoryDiffs {
				h.Diff = nil
			}
		}
		if h.Before == nil {
			continue
		}
		if kept++; kept > maxHistorySnapshots {
			h.Before = nil
		}
	}
}

// Log records an action that does not touch the settings (e.g. a lesson).
func (ds *DraftStore) Log(by, source, action string, summary []string, now time.Time) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: action, Summary: summary})
	_ = ds.saveLocked()
}

// RecordSave logs a direct settings save from the /cs-ai page.
func (ds *DraftStore) RecordSave(before, after Settings, by string, now time.Time) {
	changes := describeChanges(normalized(before), after)
	if len(changes) == 0 {
		return
	}
	b := cloneSettings(before)
	diff := diffSettings(normalized(before), after, diffLinesHistory)
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.logLocked(HistoryEntry{At: now, By: by, Source: sourceAdmin, Action: "settings_save", Summary: changes, Before: &b, Diff: diff})
	_ = ds.saveLocked()
}

// editableKeys are the settings keys a draft patch may set. Media files go
// through AddMedia/DeleteMedia; a patch may only edit their texts.
func editableKey(k string) bool {
	if k == "updated_at" || k == "updated_by" {
		return false
	}
	_, ok := fieldTab[k]
	return ok
}

// Patch sets whole top-level fields of the draft (starting one if needed).
func (ds *DraftStore) Patch(changes map[string]json.RawMessage, note, by, source string, now time.Time) (DraftView, error) {
	if len(changes) == 0 {
		return DraftView{}, errors.New("tidak ada perubahan yang dikirim")
	}
	keys := make([]string, 0, len(changes))
	for k := range changes {
		if !editableKey(k) {
			return DraftView{}, fmt.Errorf("bagian %q tidak dikenal atau tidak bisa diubah", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	note = truncate(strings.TrimSpace(note), 500)
	if note == "" && source == sourceMCP {
		return DraftView{}, errNoteRequired
	}

	ds.mu.Lock()
	defer ds.mu.Unlock()
	fresh := ds.d.Draft == nil
	d := ds.startLocked(by, source, now)
	prev := cloneSettings(d.Settings)

	fields := settingsFields(d.Settings)
	for _, k := range keys {
		if k == "media" {
			continue
		}
		fields[k] = changes[k]
	}
	raw, _ := json.Marshal(fields)
	var next Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		if fresh {
			ds.d.Draft = nil
		}
		return DraftView{}, fmt.Errorf("format data tidak valid: %w", err)
	}
	next.Media = cloneSettings(d.Settings).Media
	if m, ok := changes["media"]; ok {
		var in []MediaItem
		if err := json.Unmarshal(m, &in); err != nil {
			if fresh {
				ds.d.Draft = nil
			}
			return DraftView{}, fmt.Errorf("format galeri tidak valid: %w", err)
		}
		for i := range next.Media {
			for _, it := range in {
				if strings.EqualFold(it.Code, next.Media[i].Code) {
					next.Media[i].Description, next.Media[i].Caption = it.Description, it.Caption
				}
			}
		}
	}
	next.UpdatedAt, next.UpdatedBy = d.Base.UpdatedAt, d.Base.UpdatedBy
	if err := next.Validate(); err != nil {
		if fresh {
			ds.d.Draft = nil
		}
		return DraftView{}, err
	}
	d.Settings = next
	d.UpdatedAt = now
	if note != "" {
		d.Note = note
		d.Notes = append(d.Notes, DraftNote{At: now, By: by, Source: source, Text: note})
		if n := len(d.Notes) - maxDraftNotes; n > 0 {
			d.Notes = append([]DraftNote(nil), d.Notes[n:]...)
		}
	}
	summary := describeChanges(prev, next)
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: "draft_update", Summary: summary, Note: note,
		Diff: diffSettings(prev, next, diffLinesHistory)})
	if err := ds.saveLocked(); err != nil {
		return DraftView{}, err
	}
	return ds.viewLocked(), nil
}

// AddMedia stores an image in the draft gallery under a file name that no live
// item uses, so the live image keeps working until the draft is applied.
func (ds *DraftStore) AddMedia(item MediaItem, data []byte, by, source string, now time.Time) (MediaItem, error) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	d := ds.startLocked(by, source, now)
	ext := filepath.Ext(item.File)
	item.File = fmt.Sprintf("%s-d%s%s", item.Code, newID(), ext)
	if err := ds.settings.writeMediaFile(item.File, data); err != nil {
		return MediaItem{}, err
	}
	replaced := false
	for i, m := range d.Settings.Media {
		if m.Code == item.Code {
			ds.removeDraftFileLocked(m.File)
			d.Settings.Media[i] = item
			replaced = true
		}
	}
	if !replaced {
		d.Settings.Media = append(d.Settings.Media, item)
	}
	d.UpdatedAt = now
	verb := "tambah"
	if replaced {
		verb = "ganti"
	}
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: "draft_media_add",
		Summary: []string{fmt.Sprintf("%s: %s gambar %s (draf)", fieldName("media"), verb, item.Code)}})
	return item, ds.saveLocked()
}

// DeleteMedia removes an image from the draft gallery.
func (ds *DraftStore) DeleteMedia(code, by, source string, now time.Time) error {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	d := ds.startLocked(by, source, now)
	kept := make([]MediaItem, 0, len(d.Settings.Media))
	found := false
	for _, m := range d.Settings.Media {
		if strings.EqualFold(m.Code, code) {
			found = true
			ds.removeDraftFileLocked(m.File)
			continue
		}
		kept = append(kept, m)
	}
	if !found {
		if len(changedFields(d.Base, d.Settings)) == 0 {
			ds.d.Draft = nil
		}
		return errNotFound
	}
	d.Settings.Media = kept
	d.UpdatedAt = now
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: "draft_media_delete",
		Summary: []string{fmt.Sprintf("%s: hapus gambar %s (draf)", fieldName("media"), code)}})
	return ds.saveLocked()
}

// removeDraftFileLocked deletes a media file that only the draft uses.
func (ds *DraftStore) removeDraftFileLocked(file string) {
	if file == "" {
		return
	}
	for _, m := range ds.settings.Get().Media {
		if m.File == file {
			return
		}
	}
	ds.settings.removeMediaFile(file)
}

// DraftMedia finds an image of the draft gallery.
func (ds *DraftStore) DraftMedia(code string) (MediaItem, bool) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.d.Draft == nil {
		return MediaItem{}, false
	}
	return ds.d.Draft.Settings.MediaByCode(code)
}

// Discard drops the draft and the images only it used.
func (ds *DraftStore) Discard(by, source string, now time.Time) error {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.d.Draft == nil {
		return errNoDraft
	}
	live := normalized(ds.settings.Get())
	summary := describeChanges(live, ds.d.Draft.Settings)
	diff := diffSettings(live, ds.d.Draft.Settings, diffLinesHistory)
	note := ds.d.Draft.Note
	for _, m := range ds.d.Draft.Settings.Media {
		ds.removeDraftFileLocked(m.File)
	}
	ds.d.Draft = nil
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: "draft_discard", Summary: summary, Note: note, Diff: diff})
	return ds.saveLocked()
}

// Apply copies the draft's changed fields onto the live settings. Fields that
// an admin also changed since the draft started are a conflict unless force.
func (ds *DraftStore) Apply(force bool, by string, now time.Time) (Settings, []string, error) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	d := ds.d.Draft
	if d == nil {
		return Settings{}, nil, errNoDraft
	}
	liveRaw := ds.settings.Get()
	live := normalized(liveRaw)
	if c := ds.conflictsLocked(live); len(c) > 0 && !force {
		return Settings{}, nil, &ConflictError{Fields: c}
	}
	changed := changedFields(d.Base, d.Settings)
	if len(changed) == 0 {
		ds.d.Draft = nil
		_ = ds.saveLocked()
		return liveRaw, []string{}, nil
	}
	fields, df := settingsFields(live), settingsFields(d.Settings)
	for _, k := range changed {
		fields[k] = df[k]
	}
	raw, _ := json.Marshal(fields)
	var next Settings
	if err := json.Unmarshal(raw, &next); err != nil {
		return Settings{}, nil, err
	}
	// Drop gallery items whose file has gone (e.g. deleted from the live
	// gallery after the draft was made).
	media := make([]MediaItem, 0, len(next.Media))
	for _, m := range next.Media {
		if ds.settings.mediaFileExists(m.File) {
			media = append(media, m)
		}
	}
	next.Media = media
	summary := describeChanges(live, next)
	diff := diffSettings(live, next, diffLinesHistory)
	saved, err := ds.settings.Replace(next, by, now)
	if err != nil {
		return Settings{}, nil, err
	}
	before := cloneSettings(liveRaw)
	note := d.Note
	ds.d.Draft = nil
	ds.logLocked(HistoryEntry{At: now, By: by, Source: sourceAdmin, Action: "draft_apply", Summary: summary,
		Note: note, Before: &before, Diff: diff})
	if err := ds.saveLocked(); err != nil {
		return saved, summary, err
	}
	return saved, summary, nil
}

// HistoryView is a history entry without its settings snapshot.
type HistoryView struct {
	HistoryEntry
	Before     *Settings `json:"before,omitempty"`
	Restorable bool      `json:"restorable"`
}

// History returns the log, newest first.
func (ds *DraftStore) History(limit int) []HistoryView {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	out := make([]HistoryView, 0, len(ds.d.History))
	for i := len(ds.d.History) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		e := ds.d.History[i]
		out = append(out, HistoryView{HistoryEntry: e, Restorable: e.Before != nil})
	}
	return out
}

// RestoreToDraft starts a draft that brings back the settings from before a
// history entry. The gallery is kept as it is now: deleted image files cannot
// come back.
func (ds *DraftStore) RestoreToDraft(id, by, source string, now time.Time) (DraftView, error) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.d.Draft != nil {
		return DraftView{}, errDraftExists
	}
	var entry *HistoryEntry
	for i := range ds.d.History {
		if ds.d.History[i].ID == id {
			entry = &ds.d.History[i]
		}
	}
	if entry == nil {
		return DraftView{}, errNotFound
	}
	if entry.Before == nil {
		return DraftView{}, errors.New("entri ini tidak menyimpan pengaturan sebelumnya, jadi tidak bisa dikembalikan")
	}
	live := normalized(ds.settings.Get())
	target := cloneSettings(*entry.Before)
	target.Media = cloneSettings(live).Media
	target.UpdatedAt, target.UpdatedBy = live.UpdatedAt, live.UpdatedBy
	if err := target.Validate(); err != nil {
		return DraftView{}, fmt.Errorf("pengaturan lama tidak lolos pemeriksaan sekarang: %w", err)
	}
	if len(changedFields(live, target)) == 0 {
		return DraftView{}, errors.New("pengaturan sekarang sudah sama dengan versi itu")
	}
	when := entry.At.In(time.Local).Format("2 Jan 2006 15:04")
	note := "Mengembalikan pengaturan sebelum perubahan " + when
	ds.d.Draft = &Draft{Base: live, Settings: target, CreatedAt: now, UpdatedAt: now, By: by, Source: source,
		Note: note, Notes: []DraftNote{{At: now, By: by, Source: source, Text: note}}}
	ds.logLocked(HistoryEntry{At: now, By: by, Source: source, Action: "restore_to_draft",
		Summary: describeChanges(live, target), Note: note, Diff: diffSettings(live, target, diffLinesHistory)})
	if err := ds.saveLocked(); err != nil {
		return DraftView{}, err
	}
	return ds.viewLocked(), nil
}

// DraftSettings returns the draft settings, if any.
func (ds *DraftStore) DraftSettings() (Settings, bool) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.d.Draft == nil {
		return Settings{}, false
	}
	return cloneSettings(ds.d.Draft.Settings), true
}
