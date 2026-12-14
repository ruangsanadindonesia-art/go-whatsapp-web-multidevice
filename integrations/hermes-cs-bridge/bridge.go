package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Bridge receives GOWA webhooks for the CS device, asks Hermes for a reply and
// sends it back through GOWA. Admins take over by replying from the CS phone
// (the chat is then paused) or by sending "AI ON/OFF <number>" to the CS number.
// Behaviour that admins tune lives in settings (editable at /cs-ai).
type Bridge struct {
	cfg      Config
	gowa     Sender
	agent    Agent
	store    *Store
	settings *SettingsStore
	events   EventSink      // lead events for the Dashboard CRM; nil = off
	jadwal   JadwalSource   // class schedules from the Dashboard; nil = off
	triggers TriggerSource  // CTWA/LPWA trigger texts from the Dashboard; nil = off
	learning *LearningStore // cases/lessons learned from admin replies; nil = off
	drafts   *DraftStore    // reviewed drafts and change history of the settings
	log      *slog.Logger
	now      func() time.Time
	ctx      context.Context
	wg       sync.WaitGroup
	mu       sync.Mutex
	chats    map[string]*chat
	seen     map[string]time.Time // processed message ids (dedupe of webhook retries)
	sentID   map[string]time.Time // ids of messages this bridge sent
}

type chat struct {
	work     sync.Mutex // serialises AI turns of one chat
	pending  []pendingMsg
	name     string
	phone    string
	timer    *time.Timer
	firstAt  time.Time
	lastInbound time.Time
	hits     []time.Time
	notified bool // rate-limit notice already sent in this window
	history  []Turn // recent turns for learning from admin replies (memory only)
}

// webhookEvent is the subset of the GOWA webhook payload the bridge needs.
// See docs/webhook-payload.md in this repository.
type webhookEvent struct {
	Event     string         `json:"event"`
	SessionID string         `json:"session_id"`
	Payload   map[string]any `json:"payload"`
}

var handoffRe = regexp.MustCompile(`(?is)\[\[\s*HANDOFF\s*(?::\s*(.*?))?\]\]`)
var adminCmdRe = regexp.MustCompile(`(?i)^\s*AI\s+(ON|OFF|STATUS)\s*([+0-9 \-]*)\s*$`)

func NewBridge(ctx context.Context, cfg Config, gowa Sender, agent Agent, store *Store, settings *SettingsStore, log *slog.Logger) *Bridge {
	return &Bridge{cfg: cfg, gowa: gowa, agent: agent, store: store, settings: settings, log: log, now: time.Now, ctx: ctx,
		drafts: &DraftStore{settings: settings}, // in memory until main loads the file
		chats: map[string]*chat{}, seen: map[string]time.Time{}, sentID: map[string]time.Time{}}
}

// Wait blocks until all in-flight AI turns finished (used on shutdown and in tests).
func (b *Bridge) Wait() { b.wg.Wait() }

func (b *Bridge) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", b.handleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		out := map[string]any{"status": "ok", "paused_chats": len(b.store.ActivePauses(b.now()))}
		out["outbound"] = b.cfg.OutboundToken != ""
		if o, ok := b.events.(*DashboardOutbox); ok && o != nil {
			out["dashboard_pending"] = o.Pending()
		}
		if list, at, ok := b.jadwalList(); ok {
			out["jadwal"] = len(list)
			out["jadwal_fetched_at"] = at.UTC().Format(time.RFC3339)
		}
		if b.triggers != nil {
			if list, at, ok := b.triggers.Triggers(); ok {
				out["sumber_lead_pemicu"] = len(list)
				out["sumber_lead_fetched_at"] = at.UTC().Format(time.RFC3339)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	if b.cfg.OutboundToken != "" {
		mux.HandleFunc("POST /api/outbound", b.handleOutbound)
	}
	b.adminRoutes(mux)
	return mux
}

func (b *Bridge) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if !validSignature(body, r.Header.Get("X-Hub-Signature-256"), b.cfg.WebhookSecret) {
		b.log.Warn("rejected webhook with invalid signature", "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var ev webhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	// Answer GOWA immediately; the AI turn runs in the background.
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
	b.handleEvent(ev)
}

func validSignature(body []byte, header, secret string) bool {
	got, ok := strings.CutPrefix(strings.TrimSpace(header), "sha256=")
	if !ok {
		return false
	}
	gotBytes, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(gotBytes, mac.Sum(nil))
}

func str(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func ignoredChat(chatID string) bool {
	return chatID == "" || strings.HasSuffix(chatID, "@g.us") || strings.HasSuffix(chatID, "@broadcast") ||
		strings.HasSuffix(chatID, "@newsletter")
}

var mediaLabels = []struct{ key, label string }{
	{"image", "gambar"}, {"video", "video"}, {"audio", "pesan suara"}, {"document", "dokumen"},
	{"sticker", "stiker"}, {"location", "lokasi"}, {"contact", "kontak"},
}

// mediaKind returns the media type label of a message, or "".
func mediaKind(p map[string]any) string {
	for _, m := range mediaLabels {
		if v, ok := p[m.key]; ok && v != nil {
			return m.label
		}
	}
	return ""
}

// mediaNote describes media to the AI. After payment info went out, an image or
// document is very likely a transfer proof, and the AI is told so.
func mediaNote(kind string, hasText, paymentSent bool) string {
	if kind == "" {
		return ""
	}
	if paymentSent && (kind == "gambar" || kind == "dokumen") {
		return fmt.Sprintf("[Pengirim mengirim %s. Info pembayaran sudah dikirim sebelumnya, jadi ini kemungkinan besar BUKTI TRANSFER. Anda tidak bisa membuka isinya.]", kind)
	}
	if hasText {
		return fmt.Sprintf("[Pesan ini disertai %s yang tidak bisa Anda buka.]", kind)
	}
	return fmt.Sprintf("[Pengirim mengirim %s tanpa teks. Anda tidak bisa membuka isinya.]", kind)
}

func (b *Bridge) handleEvent(ev webhookEvent) {
	if ev.Event != "message" || ev.Payload == nil {
		return
	}
	// A per-device webhook only carries the CS device, but guard anyway in case
	// the bridge URL is also configured as a global webhook.
	if ev.SessionID != "" && ev.SessionID != b.cfg.GowaDeviceID {
		return
	}
	p := ev.Payload
	id, chatID := str(p, "id"), str(p, "chat_id")
	if ignoredChat(chatID) {
		return
	}
	now := b.now()
	if id != "" && !b.markSeen(id, now) {
		return
	}
	s := b.settings.Get()
	text := strings.TrimSpace(str(p, "body"))
	fromMe, _ := p["is_from_me"].(bool)

	if fromMe {
		// Typed by a person on the CS phone (messages sent through the API do
		// not come back as events, and our own ids are filtered anyway).
		if b.isOwnSent(id) {
			return
		}
		ref := b.leadFor(chatID)
		// A chat with an admin number is not a lead: pause it, record nothing.
		ref.skipCRM = isAdmin(s, normalizePhone(chatID))
		b.emit(ref, "message.out", eventIDFor("out", id), messageTime(p, now),
			map[string]any{"wa_message_id": id, "body": text, "media_type": mediaKind(p), "sender": "admin"})
		b.pause(ref, now.Add(s.PauseDuration()), "admin membalas dari HP")
		b.dropPending(chatID)
		if !ref.skipCRM {
			b.learnFromAdmin(chatID, text, now)
		}
		b.log.Info("admin took over chat; AI paused", "chat", chatID, "for", s.PauseDuration())
		return
	}

	from := str(p, "from")
	phone := ""
	if strings.HasSuffix(from, "@s.whatsapp.net") {
		phone = normalizePhone(from)
	} else if strings.HasSuffix(chatID, "@s.whatsapp.net") {
		phone = normalizePhone(chatID)
	}
	b.store.RememberPhone(phone, chatID)

	admin := phone != "" && isAdmin(s, phone)
	if admin {
		if m := adminCmdRe.FindStringSubmatch(text); m != nil {
			b.wg.Add(1)
			go func() { defer b.wg.Done(); b.adminCommand(chatID, strings.ToUpper(m[1]), normalizePhone(m[2])) }()
			return
		}
	}
	name := str(p, "sender_display_name")
	if name == "" {
		name = str(p, "from_name")
	}
	kind := mediaKind(p)
	paymentSent := b.store.PaymentSentRecently(chatID, now)

	// Every lead message goes to the Dashboard CRM, also while the AI is off
	// or paused. Admin numbers writing to the CS number are not leads.
	if !admin {
		b.store.RememberLeadChat(chatID, now)
		b.mu.Lock()
		c, ok := b.chats[chatID]
		if !ok {
			c = &chat{}
			b.chats[chatID] = c
		}
		c.lastInbound = now
		b.mu.Unlock()
		ref := leadRef{chatID: chatID, phone: phone, name: name}
		at := messageTime(p, now)
		b.emit(ref, "message.in", eventIDFor("in", id), at,
			map[string]any{"wa_message_id": id, "body": text, "media_type": kind})
		if info, ok := detectLeadSource(p, text, s, b.sourceTriggers(), now); ok {
			b.store.SetLeadSource(chatID, info)
			b.log.Info("lead source detected", "chat", chatID, "source", info.Source, "ad", info.AdID)
		}
		if text != "" {
			b.remember(chatID, "lead", text, at)
		} else if kind != "" {
			b.remember(chatID, "lead", "["+kind+"]", at)
		}
		if paymentSent && (kind == "gambar" || kind == "dokumen") {
			b.emit(ref, "proof.received", eventIDFor("proof", id), at, map[string]any{"media_type": kind})
		}
	}

	if !s.Enabled {
		b.log.Info("CS AI disabled in settings; message left for admins", "chat", chatID)
		return
	}
	item := pendingMsg{text: text}
	var img *imageRef
	if kind == "gambar" && b.cfg.VisionEnabled {
		img = imageRefFrom(p, id, chatID)
	}
	if img != nil {
		item.img = img
		item.noteOK, item.noteFail = imageNotes(text != "", paymentSent)
	} else if note := mediaNote(kind, text != "", paymentSent); note != "" {
		item.text = strings.TrimSpace(text + "\n" + note)
	}
	if item.text == "" && item.img == nil {
		return
	}
	if _, paused := b.store.PausedUntil(chatID, now); paused {
		b.log.Info("chat paused, AI stays silent", "chat", chatID)
		return
	}
	b.enqueue(chatID, phone, name, item, now, s)
}

func (b *Bridge) markSeen(id string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, t := range b.seen {
		if now.Sub(t) > time.Hour {
			delete(b.seen, k)
		}
	}
	if _, dup := b.seen[id]; dup {
		return false
	}
	b.seen[id] = now
	return true
}

func (b *Bridge) isOwnSent(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.sentID[id]
	return ok
}

func isAdmin(s Settings, phone string) bool {
	for _, a := range s.AdminNumbers {
		if a == phone {
			return true
		}
	}
	return false
}

func (b *Bridge) dropPending(chatID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c, ok := b.chats[chatID]; ok {
		c.pending = nil
		b.stopTimer(c)
	}
}

// stopTimer cancels a pending debounce timer; the caller holds b.mu. A timer
// that was stopped before firing never runs its func, so its wg slot is
// released here. One that already fired releases its own slot.
func (b *Bridge) stopTimer(c *chat) {
	if c.timer != nil {
		if c.timer.Stop() {
			b.wg.Done()
		}
		c.timer = nil
	}
}

// enqueue buffers a message and (re)starts the debounce timer so several quick
// messages become one AI turn.
func (b *Bridge) enqueue(chatID, phone, name string, item pendingMsg, now time.Time, s Settings) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.chats[chatID]
	if !ok {
		c = &chat{}
		b.chats[chatID] = c
	}
	c.name, c.phone = name, phone

	// Rate limit per chat within a sliding hour.
	kept := c.hits[:0]
	for _, t := range c.hits {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	c.hits = kept
	if s.RateLimitPerHour > 0 && len(c.hits) >= s.RateLimitPerHour {
		if !c.notified {
			c.notified = true
			text := strings.TrimSpace(item.text + "\n" + item.noteFail)
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				if s.RateLimitMessage != "" {
					b.sendLead(leadRef{chatID: chatID, phone: phone, name: name}, s.RateLimitMessage)
				}
				b.handoff(chatID, phone, name, text, fmt.Sprintf("batas %d pesan/jam terlampaui", s.RateLimitPerHour))
			}()
		}
		b.log.Warn("rate limit reached, message ignored", "chat", chatID)
		return
	}
	if len(c.hits) == 0 {
		c.notified = false
	}
	c.hits = append(c.hits, now)

	if len(c.pending) == 0 {
		c.firstAt = now
	}
	c.pending = append(c.pending, item)
	b.stopTimer(c)
	wait := s.Debounce()
	if rest := b.cfg.DebounceMaxWait - now.Sub(c.firstAt); rest < wait {
		wait = max(rest, 0)
	}
	b.wg.Add(1)
	var t *time.Timer
	t = time.AfterFunc(wait, func() {
		defer b.wg.Done()
		b.mu.Lock()
		if c.timer != t { // superseded by a newer message
			b.mu.Unlock()
			return
		}
		c.timer = nil
		b.mu.Unlock()
		b.flush(chatID, c)
	})
	c.timer = t
}

func (b *Bridge) flush(chatID string, c *chat) {
	c.work.Lock()
	defer c.work.Unlock()

	b.mu.Lock()
	msgs := c.pending
	c.pending = nil
	name, phone := c.name, c.phone
	b.mu.Unlock()
	if len(msgs) == 0 {
		return
	}
	now := b.now()
	if _, paused := b.store.PausedUntil(chatID, now); paused {
		return
	}
	s := b.settings.Get()
	if !s.Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, b.cfg.HermesTimeout+40*time.Second)
	defer cancel()
	if s.Typing {
		b.gowa.Typing(ctx, chatID, true)
		defer b.gowa.Typing(context.WithoutCancel(ctx), chatID, false)
	}
	joined, images := b.collectImages(ctx, msgs)
	userText := truncate(joined, b.cfg.MaxMessageChars)

	jadwal, _, jadwalOK := b.jadwalList()
	extra := promptExtra{lessons: b.learning.ActiveLessons()}
	if info, ok := b.store.LeadSource(chatID, now); ok {
		extra.leadSource = &info
	}
	system := buildSystemPromptFull(s, name, now, b.store.PaymentSentRecently(chatID, now), b.store.RecentOutbound(chatID, now), jadwal, jadwalOK, extra)
	session := b.sessionID(chatID, phone)
	var reply string
	var err error
	if va, ok := b.agent.(VisionAgent); ok && len(images) > 0 {
		reply, err = va.ReplyWithImages(ctx, session, system, userText, images)
		if err != nil && rejectedInput(err) {
			// Older Hermes or a model without vision: answer from text only.
			b.log.Warn("hermes refused images, retrying text-only", "chat", chatID, "err", err)
			joined, _ = b.collectImages(ctx, textOnly(msgs))
			userText = truncate(joined, b.cfg.MaxMessageChars)
			reply, err = b.agent.Reply(ctx, session, system, userText)
		}
	} else {
		reply, err = b.agent.Reply(ctx, session, system, userText)
	}
	if err != nil {
		b.log.Error("hermes failed", "chat", chatID, "err", err)
		b.sendLead(leadRef{chatID: chatID, phone: phone, name: name}, s.FallbackMessage)
		b.handoff(chatID, phone, name, userText, "AI tidak tersedia: "+truncate(err.Error(), 120))
		return
	}

	out := renderReply(reply, s)
	for _, w := range out.Warnings {
		b.log.Warn("reply rendering", "chat", chatID, "detail", w)
	}
	if out.Handoff && out.Text == "" {
		out.Text = s.HandoffMessage
	}
	if out.Text == "" && len(out.Images) == 0 {
		b.log.Warn("hermes returned empty reply", "chat", chatID)
		out.Text = s.FallbackMessage
		out.Handoff, out.Reason = true, "AI tidak memberi jawaban"
	}
	ref := leadRef{chatID: chatID, phone: phone, name: name}
	sentID := ""
	if out.Text != "" {
		sentID = b.sendLead(ref, out.Text)
	}
	if sentID != "" {
		b.store.CountAITurn(chatID)
		b.remember(chatID, "ai", out.Text, b.now())
	}
	for _, img := range out.Images {
		b.sendImage(ref, img)
	}
	// No automatic funnel movement unless a real WhatsApp text was sent.
	// Recommendation additionally requires official package name AND price
	// to be present in the delivered message, not merely a guessed AI marker.
	if sentID != "" && out.FunnelStage != "" {
		stage := out.FunnelStage
		if stage == "rekomendasi" {
			pkg, ok := s.Package(out.FunnelPackage)
			message := strings.ToLower(out.Text)
			if !ok || !strings.Contains(message, strings.ToLower(pkg.Name)) ||
				!strings.Contains(message, strings.ToLower(pkg.Price)) {
				stage = ""
				b.log.Warn("ignored unverified recommendation milestone", "chat", chatID, "package", out.FunnelPackage)
			}
		}
		if stage != "" {
			b.emit(ref, "conversation.stage", eventIDFor("stage", sentID), b.now(),
				map[string]any{"stage": stage, "wa_message_id": sentID, "paket_kode": out.FunnelPackage})
		}
	}
	if out.JadwalKode != "" {
		// Recorded only when the reply really went out and the schedule is
		// one the Dashboard currently offers.
		if _, ok := jadwalByKode(jadwal, out.JadwalKode); !ok {
			b.log.Warn("ignored unknown schedule marker", "chat", chatID, "jadwal", out.JadwalKode)
		} else if sentID != "" {
			b.emit(ref, "schedule.selected", eventIDFor("jadwal", sentID), b.now(),
				map[string]any{"jadwal_kode": out.JadwalKode, "wa_message_id": sentID})
		}
	}
	// Gender and a requested schedule are recorded only when the reply really
	// went out. The Dashboard fills an empty gender only, and groups identical
	// requests into one proposal for Admin Kelas to open or reject.
	if sentID != "" && out.Gender != "" {
		b.emit(ref, "gender.detected", eventIDFor("gender", sentID), b.now(),
			map[string]any{"gender": out.Gender, "wa_message_id": sentID})
	}
	if sentID != "" && out.UsulJadwal != nil {
		u := out.UsulJadwal
		b.emit(ref, "schedule.requested", eventIDFor("usul", sentID), b.now(),
			map[string]any{"hari": u.Hari, "jam_mulai": u.JamMulai, "level": u.Level,
				"keterangan": u.Keterangan, "wa_message_id": sentID})
	}
	if out.FormSent {
		b.emit(ref, "form.sent", "", b.now(), map[string]any{})
	}
	if out.PaymentSent {
		b.store.MarkPaymentSent(chatID, b.now())
		b.emit(ref, "payment_info.sent", "", b.now(),
			map[string]any{"paket_kode": out.PaymentPaket, "nominal_text": out.PaymentNominal})
	}
	if out.Handoff {
		b.handoff(chatID, phone, name, userText, out.Reason)
	}
}

// sourceTriggers returns the Dashboard's CTWA/LPWA trigger texts (nil when off
// or not fetched yet).
func (b *Bridge) sourceTriggers() []SourceTrigger {
	if b.triggers == nil {
		return nil
	}
	list, _, _ := b.triggers.Triggers()
	return list
}

// jadwalList returns the schedules for the prompt (ok=false when unknown).
func (b *Bridge) jadwalList() ([]Jadwal, time.Time, bool) {
	if b.jadwal == nil {
		return nil, time.Time{}, false
	}
	return b.jadwal.Jadwal()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func (b *Bridge) sessionID(chatID, phone string) string {
	key := phone
	if key == "" {
		key = chatID
	}
	var sb strings.Builder
	for _, r := range key {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('_')
		}
	}
	return b.cfg.SessionPrefix + sb.String()
}

// parseHandoff strips the [[HANDOFF: reason]] marker from an AI reply.
func parseHandoff(reply string) (clean, reason string, handoff bool) {
	m := handoffRe.FindStringSubmatch(reply)
	if m == nil {
		return strings.TrimSpace(reply), "", false
	}
	reason = strings.TrimSpace(m[1])
	if reason == "" {
		reason = "AI meminta bantuan admin"
	}
	return strings.TrimSpace(handoffRe.ReplaceAllString(reply, "")), reason, true
}

var boldRe = regexp.MustCompile(`\*\*(.+?)\*\*`)
var headingRe = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)

// toWhatsAppMarkdown converts common Markdown from LLMs to WhatsApp formatting.
func toWhatsAppMarkdown(s string) string {
	s = boldRe.ReplaceAllString(s, "*$1*")
	return headingRe.ReplaceAllString(s, "*$1*")
}

func (b *Bridge) handoff(chatID, phone, name, lastText, reason string) {
	s := b.settings.Get()
	until := b.now().Add(s.PauseDuration())
	ref := leadRef{chatID: chatID, phone: phone, name: name}
	contact := chatID
	cmdTarget := chatID
	if phone != "" {
		contact = "https://wa.me/" + phone
		cmdTarget = phone
	}
	// The marker may carry "reason | needs summary" for the admin.
	summary := ""
	if r, sum, ok := strings.Cut(reason, "|"); ok {
		reason, summary = strings.TrimSpace(r), strings.TrimSpace(sum)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "🔔 *CS AI butuh admin*\nDari: %s\nKontak: %s\nAlasan: %s\n", orDash(name), contact, orDash(reason))
	if summary != "" {
		fmt.Fprintf(&sb, "Ringkasan: %s\n", summary)
	}
	fmt.Fprintf(&sb, "\nPesan terakhir:\n%s\n\nAI diam di chat ini sampai %s.\nBalas pengirim dari HP nomor CS, atau kirim \"AI ON %s\" ke nomor CS untuk mengaktifkan AI lagi.",
		truncate(lastText, 500), until.Format("02 Jan 15:04"), cmdTarget)
	msg := sb.String()
	b.emit(ref, "handoff", "", b.now(), map[string]any{"reason": reason, "summary": summary})
	b.pause(ref, until, reason)
	if len(s.AdminNumbers) == 0 {
		b.log.Warn("handoff without admin numbers; set them at /cs-ai", "chat", chatID)
	}
	for _, admin := range s.AdminNumbers {
		b.send(admin+"@s.whatsapp.net", msg)
	}
	b.log.Info("handoff to admin", "chat", chatID, "reason", reason)
}

func (b *Bridge) adminCommand(adminChat, cmd, target string) {
	now := b.now()
	pause := b.settings.Get().PauseDuration()
	switch cmd {
	case "STATUS":
		pauses := b.store.ActivePauses(now)
		if len(pauses) == 0 {
			b.send(adminChat, "AI aktif di semua chat. Tidak ada chat yang sedang dijeda.")
			return
		}
		var sb strings.Builder
		sb.WriteString("Chat yang AI-nya sedang dijeda:\n")
		for chatID, p := range pauses {
			fmt.Fprintf(&sb, "- %s sampai %s (%s)\n", chatID, p.Until.Format("02 Jan 15:04"), p.Reason)
		}
		b.send(adminChat, strings.TrimSpace(sb.String()))
	case "ON", "OFF":
		if target == "" {
			b.send(adminChat, "Format: AI ON 628xxx atau AI OFF 628xxx")
			return
		}
		chatID := b.store.ChatForPhone(target)
		ref := b.leadFor(chatID)
		if ref.phone == "" {
			ref.phone = target
		}
		if cmd == "ON" {
			_ = b.store.ClearPause(chatID)
			b.emit(ref, "ai.resumed", "", now, map[string]any{"reason": "diaktifkan oleh admin"})
			b.send(adminChat, fmt.Sprintf("AI diaktifkan lagi untuk %s.", target))
		} else {
			b.pause(ref, now.Add(pause), "dimatikan oleh admin")
			b.dropPending(chatID)
			b.send(adminChat, fmt.Sprintf("AI dijeda untuk %s sampai %s.", target, now.Add(pause).Format("02 Jan 15:04")))
		}
	}
}

func (b *Bridge) rememberSent(id string) {
	if id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for k, t := range b.sentID {
		if now.Sub(t) > time.Hour {
			delete(b.sentID, k)
		}
	}
	b.sentID[id] = now
}

// send delivers a text and returns its WhatsApp id ("" on failure).
func (b *Bridge) send(chatID, text string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(b.ctx), 30*time.Second)
	defer cancel()
	id, err := b.gowa.SendText(ctx, chatID, text)
	if err != nil {
		b.log.Error("send failed", "chat", chatID, "err", err)
		return ""
	}
	b.rememberSent(id)
	return id
}

// sendLead sends an AI text to a lead and records it in the Dashboard CRM.
func (b *Bridge) sendLead(ref leadRef, text string) string {
	id := b.send(ref.chatID, text)
	if id == "" {
		return "" // not delivered, nothing to record
	}
	b.emit(ref, "message.out", eventIDFor("out", id), b.now(),
		map[string]any{"wa_message_id": id, "body": text, "sender": "ai"})
	return id
}

func (b *Bridge) sendImage(ref leadRef, m renderedImage) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(b.ctx), 60*time.Second)
	defer cancel()
	id, err := b.gowa.SendImage(ctx, ref.chatID, m.Caption, b.settings.MediaPath(m.MediaItem), m.ContentType)
	if err != nil {
		b.log.Error("send image failed", "chat", ref.chatID, "image", m.Code, "err", err)
		return
	}
	b.rememberSent(id)
	b.emit(ref, "message.out", eventIDFor("out", id), b.now(),
		map[string]any{"wa_message_id": id, "body": m.Caption, "media_type": "gambar", "sender": "ai"})
}

// pause silences the AI in a chat and tells the Dashboard CRM.
func (b *Bridge) pause(ref leadRef, until time.Time, reason string) {
	if err := b.store.SetPause(ref.chatID, until, reason); err != nil {
		b.log.Error("save pause", "err", err)
	}
	b.emit(ref, "ai.paused", "", b.now(), map[string]any{"until": until.UTC().Format(time.RFC3339), "reason": reason})
}

// eventIDFor derives a stable event id from a WhatsApp message id, so a
// message is never recorded twice; without an id a random one is used.
func eventIDFor(kind, waMessageID string) string {
	if waMessageID == "" {
		return ""
	}
	return "evt_" + kind + "_" + truncate(waMessageID, 100)
}
