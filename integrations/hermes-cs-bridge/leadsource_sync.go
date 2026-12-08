package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Trigger texts of CTWA and LPWA lead sources come from the Dashboard
// (GET /integrations/cs-ai/sumber-lead, same token as the event ingest). Admins
// keep one catalogue there (Leads > Sumber, field "Jenis"); the bridge uses it
// to tell the channel of a lead whose message carries no ad referral, which
// happens with CTWA ads too. The last good list is kept in memory and on disk.

const (
	dashboardLeadSourcePath = "/integrations/cs-ai/sumber-lead"
	leadSourceRefresh       = 2 * time.Minute
	leadSourceRetry         = 30 * time.Second
	maxSourceTriggers       = 500
)

// SourceTrigger is one prefilled text that marks a lead's channel.
type SourceTrigger struct {
	Jenis      string `json:"jenis"` // "ctwa" or "lpwa"
	Teks       string `json:"teks"`
	TeksNormal string `json:"teks_normal"`
}

// TriggerSource gives the Dashboard's trigger texts. A nil source means the
// feature is off (no Dashboard configured).
type TriggerSource interface {
	Triggers() (list []SourceTrigger, fetchedAt time.Time, ok bool)
}

// LeadSourceClient polls the Dashboard for trigger texts.
type LeadSourceClient struct {
	url, token string
	file       string
	http       *http.Client
	log        *slog.Logger

	mu        sync.RWMutex
	list      []SourceTrigger
	fetchedAt time.Time
	loaded    bool
}

type leadSourceCache struct {
	FetchedAt time.Time       `json:"fetched_at"`
	Pemicu    []SourceTrigger `json:"pemicu"`
}

// NewLeadSourceClient returns nil when the Dashboard URL or token is empty.
func NewLeadSourceClient(cfg Config, log *slog.Logger) *LeadSourceClient {
	if cfg.DashboardURL == "" || cfg.DashboardToken == "" {
		return nil
	}
	c := &LeadSourceClient{
		url: cfg.DashboardURL + dashboardLeadSourcePath, token: cfg.DashboardToken,
		file: filepath.Join(filepath.Dir(cfg.StateFile), "sumber-lead-cache.json"),
		http: &http.Client{Timeout: 10 * time.Second}, log: log,
	}
	if raw, err := os.ReadFile(c.file); err == nil {
		var cache leadSourceCache
		if json.Unmarshal(raw, &cache) == nil {
			c.list, c.fetchedAt, c.loaded = sanitizeTriggers(cache.Pemicu), cache.FetchedAt, true
		}
	}
	return c
}

func (c *LeadSourceClient) Triggers() ([]SourceTrigger, time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.list, c.fetchedAt, c.loaded
}

// Run refreshes the list until ctx ends.
func (c *LeadSourceClient) Run(ctx context.Context) {
	for {
		wait := leadSourceRefresh
		if err := c.refresh(ctx); err != nil {
			wait = leadSourceRetry
			_, at, ok := c.Triggers()
			c.log.Warn("sumber lead: refresh failed, keeping last list", "err", err, "have_list", ok, "fetched_at", at)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (c *LeadSourceClient) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errors.New("dashboard has no lead source endpoint (HTTP 404): update the Dashboard")
	default:
		return fmt.Errorf("dashboard: HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out struct {
		Pemicu []SourceTrigger `json:"pemicu"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return fmt.Errorf("invalid lead source JSON: %w", err)
	}
	list := sanitizeTriggers(out.Pemicu)
	now := time.Now().UTC()
	c.mu.Lock()
	c.list, c.fetchedAt, c.loaded = list, now, true
	c.mu.Unlock()
	if raw, err := json.Marshal(leadSourceCache{FetchedAt: now, Pemicu: list}); err == nil {
		tmp := c.file + ".tmp"
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, c.file)
		}
	}
	return nil
}

// sanitizeTriggers keeps ctwa/lpwa rows with a usable text, normalised the
// same way as the Dashboard so both sides match the same messages.
func sanitizeTriggers(in []SourceTrigger) []SourceTrigger {
	out := make([]SourceTrigger, 0, len(in))
	for _, t := range in {
		t.Jenis = strings.ToLower(strings.TrimSpace(t.Jenis))
		if t.Jenis != "ctwa" && t.Jenis != "lpwa" {
			continue
		}
		t.Teks = oneLine(t.Teks, 300)
		t.TeksNormal = normalizeTriggerText(t.TeksNormal)
		if t.TeksNormal == "" {
			t.TeksNormal = normalizeTriggerText(t.Teks)
		}
		if len([]rune(t.TeksNormal)) < 4 {
			continue
		}
		if t.Teks == "" {
			t.Teks = t.TeksNormal
		}
		out = append(out, t)
		if len(out) >= maxSourceTriggers {
			break
		}
	}
	return out
}

// normalizeTriggerText lowercases and keeps letters and digits separated by
// single spaces, like the Dashboard: "Assalamu'alaikum,  Kak!" → "assalamu alaikum kak".
func normalizeTriggerText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		} else {
			space = true
		}
	}
	return b.String()
}

// matchTrigger returns the trigger that appears as whole words in text; the
// longest (most specific) wins, as in the Dashboard.
func matchTrigger(list []SourceTrigger, text string) (SourceTrigger, bool) {
	norm := " " + normalizeTriggerText(text) + " "
	var best SourceTrigger
	found := false
	for _, t := range list {
		if t.TeksNormal == "" || (found && len(t.TeksNormal) <= len(best.TeksNormal)) {
			continue
		}
		if strings.Contains(norm, " "+t.TeksNormal+" ") {
			best, found = t, true
		}
	}
	return best, found
}
