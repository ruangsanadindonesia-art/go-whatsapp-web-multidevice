package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	domainCSAI "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/csai"
	mcpg "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// CSAIHandler exposes the /cs-ai settings (hermes-cs-bridge) to MCP clients.
// Every change lands in a draft; an admin applies it on the /cs-ai page.
type CSAIHandler struct {
	client domainCSAI.IAdminClient
}

func InitMcpCSAI(client domainCSAI.IAdminClient) *CSAIHandler {
	return &CSAIHandler{client: client}
}

// csaiSections maps each /cs-ai tab to its settings keys.
var csaiSections = map[string][]string{
	"status":      {"enabled"},
	"paket":       {"packages", "payment_text", "form_text"},
	"knowledge":   {"product_knowledge"},
	"sumber_lead": {"lead_sources"},
	"belajar":     {"learning"},
	"instruksi":   {"instructions"},
	"galeri":      {"media"},
	"operasional": {"admin_numbers", "pause_minutes", "debounce_ms", "rate_limit_per_hour", "typing", "handoff_message", "fallback_message", "rate_limit_message"},
}

const csaiWriteDescription = `Change the CS AI settings of the /cs-ai page (Ruang Sanad WhatsApp CS AI). Nothing goes live from here: every change is saved in ONE shared draft that an admin reviews and applies with "Terapkan draf" on the /cs-ai page. Tell the user to open /cs-ai to apply it. All changes and drafts are recorded in the history.

Actions:
- update_draft: changes = object of top-level settings keys with their FULL new value (arrays replace the whole list, so read get_settings or get_draft first and send the complete list). note is required: say briefly, in Indonesian, what was added or changed and why (e.g. the source the user gave); the admin reads it first. The /cs-ai page shows the admin each added, changed or removed line under its section. Keys per tab:
  Status: enabled (bool).
  Paket & Pembayaran: packages [{code,name,price,price_next,detail}], payment_text ({PAKET} and {NOMINAL} are filled in; bank account numbers come only from this text), form_text.
  Knowledge Produk: product_knowledge [{code,name,audience,needs,big_why,benefits,method,evidence,limitations,package_codes[],enabled}].
  Sumber Lead: lead_sources {ctwa,lpwa,other: {educate_first,min_turns 0-5,guidance}, lpwa_triggers[]}.
  Belajar dari Admin: learning {capture,auto_analyze,auto_after}.
  Instruksi: instructions.
  Galeri Gambar: media — only description/caption of existing images; use upload_image/delete_image to add or remove images.
  Operasional: admin_numbers[], pause_minutes, debounce_ms, rate_limit_per_hour, typing, handoff_message, fallback_message, rate_limit_message.
- discard_draft: throw the whole draft away (draft images are deleted).
- upload_image: download a public JPG/PNG/WEBP (max 5 MB) from image_url into the draft gallery as code; description says when the AI sends it.
- delete_image: remove the image code from the draft gallery.
- restore_history: start a draft that brings back the settings from before a history entry (history_id from cs_ai_read history, only entries with restorable=true).
- analyze_learning: analyse new admin-reply cases into DRAFT lessons (runs in the background).
- save_lesson: create (no lesson_id) or edit a draft lesson. Lessons saved here always stay drafts until an admin activates them; active lessons cannot be edited from here.`

func (h *CSAIHandler) AddCSAITools(mcpServer *server.MCPServer) {
	read := mcpg.NewTool("cs_ai_read",
		mcpg.WithDescription("Read the CS AI settings of the /cs-ai page (Ruang Sanad WhatsApp CS AI): live settings per tab, the pending draft made from MCP, the system prompt preview, the change history and Belajar dari Admin (cases and lessons). Read-only."),
		mcpg.WithTitleAnnotation("CS AI: read settings"),
		mcpg.WithReadOnlyHintAnnotation(true),
		mcpg.WithDestructiveHintAnnotation(false),
		mcpg.WithIdempotentHintAnnotation(true),
		mcpg.WithRawInputSchema(json.RawMessage(csaiReadSchema)),
	)
	read.InputSchema = mcpg.ToolInputSchema{}
	mcpServer.AddTool(read, h.handleRead)

	write := mcpg.NewTool("cs_ai_write",
		mcpg.WithDescription(csaiWriteDescription),
		mcpg.WithTitleAnnotation("CS AI: draft changes"),
		mcpg.WithReadOnlyHintAnnotation(false),
		mcpg.WithDestructiveHintAnnotation(true),
		mcpg.WithIdempotentHintAnnotation(false),
		mcpg.WithRawInputSchema(json.RawMessage(csaiWriteSchema)),
	)
	write.InputSchema = mcpg.ToolInputSchema{}
	mcpServer.AddTool(write, h.handleWrite)
}

func csaiResult(raw json.RawMessage, text string) *mcpg.CallToolResult {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return mcpg.NewToolResultError("jawaban CS AI bridge tidak bisa dibaca")
	}
	if _, ok := v.(map[string]any); !ok {
		v = map[string]any{"items": v}
	}
	return mcpg.NewToolResultStructured(v, text+"\n"+string(raw))
}

func csaiError(err error) *mcpg.CallToolResult {
	return mcpg.NewToolResultError(err.Error())
}

func (h *CSAIHandler) handleRead(ctx context.Context, request mcpg.CallToolRequest) (*mcpg.CallToolResult, error) {
	action, err := request.RequireString("action")
	if err != nil {
		return mcpg.NewToolResultError(err.Error()), nil
	}
	switch action {
	case "get_settings":
		raw, err := h.client.Call(ctx, http.MethodGet, "api/settings", nil)
		if err != nil {
			return csaiError(err), nil
		}
		section := request.GetString("section", "all")
		if section == "all" || section == "" {
			return csaiResult(raw, "Pengaturan CS AI yang sedang berlaku (semua tab)."), nil
		}
		keys, ok := csaiSections[section]
		if !ok {
			return mcpg.NewToolResultError(fmt.Sprintf("unknown section: %s", section)), nil
		}
		var all map[string]json.RawMessage
		if err := json.Unmarshal(raw, &all); err != nil {
			return mcpg.NewToolResultError("jawaban CS AI bridge tidak bisa dibaca"), nil
		}
		out := map[string]json.RawMessage{}
		for _, k := range append(keys, "updated_at", "updated_by") {
			if v, ok := all[k]; ok {
				out[k] = v
			}
		}
		filtered, _ := json.Marshal(out)
		return csaiResult(filtered, "Pengaturan CS AI yang sedang berlaku, bagian "+section+"."), nil
	case "get_draft":
		raw, err := h.client.Call(ctx, http.MethodGet, "api/draft", nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Draf CS AI (draft=null berarti tidak ada draf). Draf baru berlaku setelah admin menekan Terapkan di /cs-ai."), nil
	case "preview_prompt":
		path := "api/prompt-preview"
		if request.GetString("target", "live") == "draft" {
			path = "api/draft/prompt-preview"
		}
		if src := request.GetString("source", ""); src == "ctwa" || src == "lpwa" {
			path += "?source=" + src
		}
		text, err := h.client.Text(ctx, path)
		if err != nil {
			return csaiError(err), nil
		}
		return mcpg.NewToolResultText(text), nil
	case "history":
		limit := request.GetInt("limit", 30)
		if limit < 1 || limit > 200 {
			limit = 30
		}
		raw, err := h.client.Call(ctx, http.MethodGet, "api/history?limit="+strconv.Itoa(limit), nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Riwayat perubahan CS AI, terbaru dulu. Entri restorable=true bisa dikembalikan dengan cs_ai_write restore_history."), nil
	case "learning":
		raw, err := h.client.Call(ctx, http.MethodGet, "api/learning", nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Belajar dari Admin: kasus dan pelajaran."), nil
	default:
		return mcpg.NewToolResultError(fmt.Sprintf("unknown cs_ai_read action: %s", action)), nil
	}
}

const csaiApplyHint = "Belum berlaku: admin perlu membuka /cs-ai dan menekan Terapkan draf."

func (h *CSAIHandler) handleWrite(ctx context.Context, request mcpg.CallToolRequest) (*mcpg.CallToolResult, error) {
	action, err := request.RequireString("action")
	if err != nil {
		return mcpg.NewToolResultError(err.Error()), nil
	}
	args := request.GetArguments()
	switch action {
	case "update_draft":
		changes, ok := args["changes"].(map[string]any)
		if !ok || len(changes) == 0 {
			return mcpg.NewToolResultError("changes wajib diisi: objek berisi kunci pengaturan dan nilai barunya"), nil
		}
		note := strings.TrimSpace(request.GetString("note", ""))
		if note == "" {
			return mcpg.NewToolResultError("note wajib diisi: tulis singkat apa yang ditambah/diubah dan alasannya, admin membacanya paling atas di draf"), nil
		}
		raw, err := h.client.Call(ctx, http.MethodPatch, "api/draft", map[string]any{"changes": changes, "note": note})
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Draf diperbarui. "+csaiApplyHint), nil
	case "discard_draft":
		raw, err := h.client.Call(ctx, http.MethodDelete, "api/draft", nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Draf dibuang."), nil
	case "upload_image":
		code := strings.ToLower(strings.TrimSpace(request.GetString("code", "")))
		raw, err := h.client.UploadDraftImage(ctx, code, request.GetString("image_url", ""), request.GetString("description", ""), request.GetString("caption", ""))
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Gambar "+code+" masuk ke galeri draf. "+csaiApplyHint), nil
	case "delete_image":
		code := strings.ToLower(strings.TrimSpace(request.GetString("code", "")))
		raw, err := h.client.Call(ctx, http.MethodDelete, "api/draft/media/"+url.PathEscape(code), nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Gambar "+code+" dihapus dari draf. "+csaiApplyHint), nil
	case "restore_history":
		id := strings.TrimSpace(request.GetString("history_id", ""))
		raw, err := h.client.Call(ctx, http.MethodPost, "api/history/"+url.PathEscape(id)+"/restore", nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Draf pemulihan dibuat. "+csaiApplyHint), nil
	case "analyze_learning":
		raw, err := h.client.Call(ctx, http.MethodPost, "api/learning/analyze", nil)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Analisis Belajar dari Admin dimulai di latar belakang (bisa 1–2 menit). Hasilnya draf pelajaran; cek dengan cs_ai_read learning. Admin mengaktifkannya di /cs-ai."), nil
	case "save_lesson":
		body := map[string]any{
			"title":    request.GetString("title", ""),
			"when":     request.GetString("when", ""),
			"response": request.GetString("response", ""),
			"example":  request.GetString("example", ""),
			"status":   "draft",
		}
		method, path := http.MethodPost, "api/learning/lessons"
		if id := strings.TrimSpace(request.GetString("lesson_id", "")); id != "" {
			method, path = http.MethodPut, "api/learning/lessons/"+url.PathEscape(id)
		}
		raw, err := h.client.Call(ctx, method, path, body)
		if err != nil {
			return csaiError(err), nil
		}
		return csaiResult(raw, "Draf pelajaran disimpan. Admin mengaktifkannya di tab Belajar dari Admin di /cs-ai."), nil
	default:
		return mcpg.NewToolResultError(fmt.Sprintf("unknown cs_ai_write action: %s", action)), nil
	}
}
