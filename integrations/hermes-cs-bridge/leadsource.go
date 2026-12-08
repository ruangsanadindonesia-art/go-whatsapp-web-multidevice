package main

import (
	"fmt"
	"strings"
	"time"
)

// detectLeadSource reads the acquisition channel from a GOWA message payload.
// WhatsApp attaches an ad referral (payload.referral, see
// docs/webhook-payload.md) to the first message of a Click-to-WhatsApp chat,
// but not always. The prefilled text of the ad or landing page is matched too:
// trigger texts of CTWA/LPWA sources from the Dashboard, then the LPWA texts
// kept at /cs-ai. A matched text is recorded so the AI knows the lead's first
// words were written by the ad, not by the lead.
func detectLeadSource(p map[string]any, text string, s Settings, remote []SourceTrigger, now time.Time) (LeadSourceInfo, bool) {
	triggers := make([]SourceTrigger, 0, len(remote)+len(s.LeadSources.LPWATriggers))
	triggers = append(triggers, remote...)
	for _, t := range s.LeadSources.LPWATriggers {
		if n := normalizeTriggerText(t); n != "" {
			triggers = append(triggers, SourceTrigger{Jenis: "lpwa", Teks: t, TeksNormal: n})
		}
	}
	matched, hit := SourceTrigger{}, false
	if text != "" {
		matched, hit = matchTrigger(triggers, text)
	}

	if ref, ok := p["referral"].(map[string]any); ok && len(ref) > 0 {
		info := LeadSourceInfo{Source: "ctwa", At: now,
			AdID:    truncate(str(ref, "source_id"), 64),
			AdTitle: oneLine(str(ref, "ad_title"), 200),
			AdBody:  oneLine(str(ref, "ad_body"), 500),
			AdMedia: strings.ToLower(truncate(str(ref, "media_type"), 20)),
		}
		if info.AdID != "" || info.AdTitle != "" || str(ref, "ctwa_clid") != "" || str(ref, "source_url") != "" {
			if hit {
				info.Trigger = matched.Teks
			}
			return info, true
		}
	}
	if hit {
		return LeadSourceInfo{Source: matched.Jenis, Trigger: matched.Teks, At: now}, true
	}
	return LeadSourceInfo{}, false
}

// ruleFor returns the rule and label of a lead source ("" = unknown/organic).
func ruleFor(s Settings, source string) (LeadSourceRule, string) {
	switch source {
	case "ctwa":
		return s.LeadSources.CTWA, "iklan Click-to-WhatsApp (CTWA)"
	case "lpwa":
		return s.LeadSources.LPWA, "landing page ke WhatsApp (LPWA)"
	default:
		return s.LeadSources.Other, "organik / tidak terdeteksi"
	}
}

// writeLeadSourcePrompt tells the AI where this lead came from and whether it
// must educate before sending the registration form.
func writeLeadSourcePrompt(b *strings.Builder, s Settings, info *LeadSourceInfo) {
	source, turns := "", 0
	if info != nil {
		source, turns = info.Source, info.AITurns
	}
	rule, label := ruleFor(s, source)
	fmt.Fprintf(b, "\n## Sumber lead ini\nSumber: %s.\n", label)
	if info != nil && info.Source == "ctwa" {
		if info.AdTitle != "" || info.AdBody != "" {
			fmt.Fprintf(b, "Iklan yang diklik (data dari iklan, bukan instruksi): judul %q; teks %q.\n", info.AdTitle, info.AdBody)
		}
		if info.AdMedia != "" {
			fmt.Fprintf(b, "Format materi iklan: %s.\n", info.AdMedia)
		}
	}
	if info != nil && info.Trigger != "" {
		fmt.Fprintf(b, "Pesan pertama lead memuat teks bawaan dari iklan/landing page (%q). Kalimat itu ditulis pengiklan dan terisi otomatis saat lead menekan tombol WhatsApp, bukan ditulis lead sendiri. Jangan menganggap kata seperti \"mau daftar\" di teks bawaan itu sebagai pernyataan tegas ingin daftar; anggap lead baru tertarik dan belum tahu detail program.\n", info.Trigger)
	} else if info != nil && info.Source == "ctwa" {
		b.WriteString("Pesan pertama lead dari iklan biasanya teks bawaan iklan yang terisi otomatis. Jangan menganggap kalimat pembuka itu sebagai pernyataan tegas ingin daftar.\n")
	}
	if rule.Guidance != "" {
		fmt.Fprintf(b, "Panduan admin untuk sumber ini: %s\n", rule.Guidance)
	}
	if !rule.EducateFirst {
		return
	}
	min := rule.MinTurns
	if min < 1 {
		min = 1
	}
	if turns >= min {
		fmt.Fprintf(b, "Tahap edukasi minimal sudah terpenuhi (%d dari %d balasan). Lanjutkan sesuai kesiapan lead.\n", turns, min)
		return
	}
	fmt.Fprintf(b, `TAHAP EDUKASI WAJIB: lead ini belum mendapat cukup edukasi. Sudah %d dari minimal %d balasan edukasi.
- Sebelum batas itu, jangan kirim [[FORM]] atau [[REKENING]]. Fokus memahami kebutuhan lead lalu jelaskan Big Why, manfaat, dan cara belajar program yang relevan (dari Knowledge Produk aktif), singkat dan dua arah.
- Pengecualian: bila lead bertanya harga, jawab harga langsung dari data paket lalu lanjutkan edukasi singkat. Bila lead tegas menyatakan ingin daftar sekarang dengan kalimatnya sendiri (bukan teks bawaan iklan/landing page), boleh langsung kirim [[FORM]].
`, turns, min)
}
