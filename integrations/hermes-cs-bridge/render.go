package main

import (
	"regexp"
	"sort"
	"strings"
)

// renderedReply is an AI reply after the bridge replaced its markers.
type renderedReply struct {
	Text        string
	Images      []renderedImage
	FunnelStage string // discovery or rekomendasi; never shown to the lead
	FunnelPackage string
	Handoff     bool
	Reason      string
	PaymentSent bool
	FormSent    bool
	// JadwalKode is the schedule the calon santri chose ([[JADWAL:<kode>]]);
	// the bridge checks it against the open schedules before recording it.
	JadwalKode string
	// Gender is L or P from [[GENDER:..]] once the chat states it clearly.
	Gender string
	// UsulJadwal is a time the calon santri can attend that no open schedule
	// offers ([[USUL_JADWAL:hari|jam|level|keterangan]]). The Dashboard turns
	// it into a schedule proposal for Admin Kelas.
	UsulJadwal *usulJadwal
	// Package code and price of the last [[REKENING]] (for the Dashboard CRM).
	PaymentPaket, PaymentNominal string
	Warnings                     []string // unknown codes etc., for the log
}

// usulJadwal is a requested schedule, already validated. Hari is "2,4"
// (1=Senin .. 7=Ahad), JamMulai "HH:MM" WIB, Level "", "1" or "2".
type usulJadwal struct {
	Hari, JamMulai, Level, Keterangan string
}

// renderedImage binds the selected, approved gallery item to a contextual
// WhatsApp caption. When the model omits or invalidates it, use the gallery caption.
type renderedImage struct {
	MediaItem
	Caption string
}

var (
	captionPriceRe = regexp.MustCompile(`(?i)rp\.?\s*[0-9][0-9.,]*`)
	stageRe = regexp.MustCompile(`(?i)\[\[\s*TAHAP\s*:\s*(discovery|rekomendasi)(?:\s*:\s*([a-z0-9_-]+))?\s*\]\]`)
	formRe     = regexp.MustCompile(`(?i)\[\[\s*FORM\s*\]\]`)
	jadwalRe   = regexp.MustCompile(`(?i)\[\[\s*JADWAL\s*:\s*([a-z0-9-]{2,40})\s*\]\]`)
	rekeningRe = regexp.MustCompile(`(?i)\[\[\s*REKENING\s*(?::\s*([^\]\s]*)\s*)?\]\]`)
	gambarRe   = regexp.MustCompile(`(?i)\[\[\s*GAMBAR\s*:\s*([a-z0-9_-]{1,32})(?:\s*\|\s*([^\]\r\n]*))?\s*\]\]`)
	genderRe   = regexp.MustCompile(`(?i)\[\[\s*GENDER\s*:\s*([a-z]+)\s*\]\]`)
	usulRe     = regexp.MustCompile(`(?i)\[\[\s*USUL_JADWAL\s*:([^\]\r\n]{1,400})\]\]`)
	usulJamRe  = regexp.MustCompile(`^([01]?[0-9]|2[0-3])[:.]([0-5][0-9])$`)
	anyMarkRe  = regexp.MustCompile(`\[\[[^\]]{0,200}\]\]`)
	blankRunRe = regexp.MustCompile(`\n{3,}`)
)

const maxImagesPerReply = 2

// renderReply turns the AI text into what is actually sent: official form and
// payment text are pasted from settings (so the model never types an account
// number), images are collected, and any other [[...]] marker is removed.
func renderReply(reply string, s Settings) renderedReply {
	var r renderedReply
	clean, reason, handoff := parseHandoff(reply)
	r.Handoff, r.Reason = handoff, reason

	// Explicit AI milestones are removed before sending. Dashboard changes
	// stage only after the corresponding WhatsApp message succeeds.
	clean = stageRe.ReplaceAllStringFunc(clean, func(m string) string {
		parts := stageRe.FindStringSubmatch(m)
		stage := strings.ToLower(parts[1])
		code := strings.ToLower(parts[2])
		if stage == "discovery" && code == "" {
			if r.FunnelStage != "rekomendasi" {
				r.FunnelStage, r.FunnelPackage = stage, ""
			}
		} else if stage == "rekomendasi" && code != "" {
			if _, valid := s.Package(code); valid {
				r.FunnelStage, r.FunnelPackage = stage, code
			} else {
				r.Warnings = append(r.Warnings, "unknown recommendation package: "+code)
			}
		} else {
			r.Warnings = append(r.Warnings, "invalid funnel stage marker")
		}
		return ""
	})

	// Schedule choice: internal marker, never shown. The last one wins.
	clean = jadwalRe.ReplaceAllStringFunc(clean, func(m string) string {
		r.JadwalKode = strings.ToLower(jadwalRe.FindStringSubmatch(m)[1])
		return ""
	})

	clean = genderRe.ReplaceAllStringFunc(clean, func(m string) string {
		switch strings.ToUpper(genderRe.FindStringSubmatch(m)[1]) {
		case "L", "IKHWAN":
			r.Gender = "L"
		case "P", "AKHWAT":
			r.Gender = "P"
		default:
			r.Warnings = append(r.Warnings, "invalid gender marker: "+m)
		}
		return ""
	})

	// Requested schedule: internal marker, never shown. The last valid one wins.
	clean = usulRe.ReplaceAllStringFunc(clean, func(m string) string {
		if u, ok := parseUsulJadwal(usulRe.FindStringSubmatch(m)[1]); ok {
			r.UsulJadwal = &u
		} else {
			r.Warnings = append(r.Warnings, "invalid schedule request marker: "+m)
		}
		return ""
	})

	// Markdown cleanup first, so the official templates are not altered.
	clean = toWhatsAppMarkdown(clean)

	if formRe.MatchString(clean) {
		r.FormSent = true
		clean = formRe.ReplaceAllLiteralString(clean, "\n"+strings.TrimSpace(s.FormText)+"\n")
	}

	clean = rekeningRe.ReplaceAllStringFunc(clean, func(m string) string {
		code := ""
		if sm := rekeningRe.FindStringSubmatch(m); len(sm) > 1 {
			code = strings.TrimSpace(sm[1])
		}
		paket, nominal := "sesuai pilihan Kakak", "akan dikonfirmasi admin"
		if p, ok := s.Package(code); ok {
			paket, nominal = p.Name, p.Price
			r.PaymentPaket, r.PaymentNominal = strings.ToLower(p.Code), p.Price
		} else {
			r.Warnings = append(r.Warnings, "unknown package code in [[REKENING]]: "+code)
		}
		r.PaymentSent = true
		txt := strings.ReplaceAll(strings.TrimSpace(s.PaymentText), "{PAKET}", paket)
		return "\n" + strings.ReplaceAll(txt, "{NOMINAL}", nominal) + "\n"
	})

	seen := map[string]bool{}
	clean = gambarRe.ReplaceAllStringFunc(clean, func(m string) string {
		parts := gambarRe.FindStringSubmatch(m)
		code := strings.ToLower(parts[1])
		item, ok := s.MediaByCode(code)
		switch {
		case !ok:
			r.Warnings = append(r.Warnings, "unknown image code: "+code)
		case seen[code]:
		case len(r.Images) >= maxImagesPerReply:
			r.Warnings = append(r.Warnings, "image limit reached, skipped: "+code)
		default:
			seen[code] = true
			caption := item.Caption
			if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
				candidate := strings.TrimSpace(parts[2])
				if len([]rune(candidate)) <= 1000 && !strings.Contains(candidate, "[[") && validCaptionPrices(candidate, s) {
					caption = toWhatsAppMarkdown(candidate)
				} else {
					r.Warnings = append(r.Warnings, "invalid contextual image caption: "+code)
				}
			}
			r.Images = append(r.Images, renderedImage{MediaItem: item, Caption: caption})
		}
		return ""
	})

	if leftovers := anyMarkRe.FindAllString(clean, -1); len(leftovers) > 0 {
		r.Warnings = append(r.Warnings, "removed unknown markers: "+strings.Join(leftovers, " "))
		clean = anyMarkRe.ReplaceAllString(clean, "")
	}

	clean = blankRunRe.ReplaceAllString(clean, "\n\n")
	r.Text = strings.TrimSpace(clean)
	return r
}

// parseUsulJadwal reads "hari|jam|level|keterangan", e.g.
// "2,4|20:00|1|Selasa & Kamis ba'da Isya". Level may be empty or "-".
func parseUsulJadwal(raw string) (usulJadwal, bool) {
	parts := strings.SplitN(raw, "|", 4)
	if len(parts) < 2 {
		return usulJadwal{}, false
	}
	seen := map[int]bool{}
	var days []string
	for _, d := range strings.Split(parts[0], ",") {
		d = strings.TrimSpace(d)
		if len(d) != 1 || d[0] < '1' || d[0] > '7' {
			return usulJadwal{}, false
		}
		n := int(d[0] - '0')
		if !seen[n] {
			seen[n] = true
			days = append(days, d)
		}
	}
	sort.Strings(days)
	jam := usulJamRe.FindStringSubmatch(strings.TrimSpace(parts[1]))
	if jam == nil {
		return usulJadwal{}, false
	}
	hour := jam[1]
	if len(hour) == 1 {
		hour = "0" + hour
	}
	u := usulJadwal{Hari: strings.Join(days, ","), JamMulai: hour + ":" + jam[2]}
	if len(parts) > 2 {
		switch lv := strings.TrimSpace(parts[2]); lv {
		case "1", "2":
			u.Level = lv
		case "", "-":
		default:
			return usulJadwal{}, false
		}
	}
	if len(parts) > 3 {
		u.Keterangan = oneLine(parts[3], 300)
	}
	return u, true
}

// validCaptionPrices prevents hallucinated monetary amounts in dynamic captions.
// A price mentioned in a caption must match an official configured package.
func validCaptionPrices(caption string, s Settings) bool {
	for _, mentioned := range captionPriceRe.FindAllString(caption, -1) {
		digits := onlyPriceDigits(mentioned)
		matched := false
		for _, p := range s.Packages {
			if digits != "" && (digits == onlyPriceDigits(p.Price) || (p.PriceNext != "" && digits == onlyPriceDigits(p.PriceNext))) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func onlyPriceDigits(s string) string {
	var b strings.Builder
	for _, ch := range s {
		if ch >= '0' && ch <= '9' {
			b.WriteRune(ch)
		}
	}
	return b.String()
}
