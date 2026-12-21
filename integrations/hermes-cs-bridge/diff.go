package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Line-level comparison of two settings, grouped by the part of the page each
// change sits in (the tab and field, the item code, and for the instruction
// text the markdown headings above the change). The /cs-ai page shows the
// blocks first, so an admin sees what was added or changed without searching
// a 20,000-character instruction, and the full comparison on request.

// DiffBlock is one run of changed lines in one place.
type DiffBlock struct {
	Kind    string   `json:"kind"` // tambah, ubah or hapus
	Where   []string `json:"where"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	// More counts lines left out of Added/Removed to keep the view small.
	More int `json:"more,omitempty"`
}

// DiffLine is one line of the full comparison. Op is " " (unchanged), "+"
// (added), "-" (removed), "@" (where the next lines sit) or "~" (unchanged
// lines left out).
type DiffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

// FieldDiff is the comparison of one settings field.
type FieldDiff struct {
	Key       string      `json:"key"`
	Name      string      `json:"name"`
	Blocks    []DiffBlock `json:"blocks"`
	Lines     []DiffLine  `json:"lines"`
	Truncated bool        `json:"truncated,omitempty"`
}

const (
	diffContext       = 2
	diffMaxBlocks     = 80
	diffMaxBlockLines = 40
	diffMaxCells      = 4_000_000
	// Line limits of the full comparison, per field.
	diffLinesView    = 1500
	diffLinesHistory = 300
)

type docLine struct {
	path []string
	text string
}

func (l docLine) key() string { return strings.Join(l.path, "\x1f") + "\x1e" + l.text }

var headingRE = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)

// markdownDoc splits text into lines, each carrying the headings above it.
func markdownDoc(prefix []string, text string) []docLine {
	if text == "" {
		return nil
	}
	var stack []string
	var out []docLine
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if m := headingRE.FindStringSubmatch(line); m != nil {
			level := len(m[1])
			if len(stack) >= level {
				stack = stack[:level-1]
			}
			for len(stack) < level-1 {
				stack = append(stack, "")
			}
			stack = append(stack, m[2])
		}
		out = append(out, docLine{path: joinPath(prefix, stack), text: line})
	}
	return out
}

func joinPath(prefix, rest []string) []string {
	p := make([]string, 0, len(prefix)+len(rest))
	p = append(p, prefix...)
	for _, s := range rest {
		if s != "" {
			p = append(p, s)
		}
	}
	return p
}

// docBuilder writes structured settings as labelled lines.
type docBuilder struct{ lines []docLine }

func (d *docBuilder) line(path []string, text string) {
	d.lines = append(d.lines, docLine{path: append([]string(nil), path...), text: text})
}

// field writes an item's field as its label and, indented under it, its
// value lines, all placed under the label so a change shows where it is. An
// empty field writes nothing.
func (d *docBuilder) field(path []string, label, value string) {
	if strings.TrimSpace(value) == "" {
		return
	}
	sub := append(append([]string(nil), path...), label)
	d.line(sub, label+":")
	for _, l := range strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n") {
		d.line(sub, "  "+l)
	}
}

// scalar writes "label: value" on one line.
func (d *docBuilder) scalar(path []string, label, value string) {
	d.line(path, label+": "+value)
}

func (d *docBuilder) item(path []string, code string) []string {
	p := append(append([]string(nil), path...), code)
	d.line(p, "■ "+code)
	return p
}

func yesNo(v bool) string {
	if v {
		return "ya"
	}
	return "tidak"
}

// fieldDoc renders one settings field as lines for comparison.
func fieldDoc(key string, s Settings) []docLine {
	var d docBuilder
	var root []string
	switch key {
	case "instructions", "payment_text", "form_text", "handoff_message", "fallback_message", "rate_limit_message":
		var text string
		switch key {
		case "instructions":
			text = s.Instructions
		case "payment_text":
			text = s.PaymentText
		case "form_text":
			text = s.FormText
		case "handoff_message":
			text = s.HandoffMessage
		case "fallback_message":
			text = s.FallbackMessage
		default:
			text = s.RateLimitMessage
		}
		return markdownDoc(nil, text)
	case "packages":
		for _, p := range s.Packages {
			ip := d.item(root, p.Code)
			d.field(ip, "Nama paket", p.Name)
			d.field(ip, "Harga (bulan pertama)", p.Price)
			d.field(ip, "Harga bulan ke-2 dst", p.PriceNext)
			d.field(ip, "Keterangan", p.Detail)
		}
	case "product_knowledge":
		for _, p := range s.ProductKnowledge {
			ip := d.item(root, p.Code)
			d.field(ip, "Nama program", p.Name)
			d.field(ip, "Aktif", yesNo(p.Enabled))
			d.field(ip, "Cocok untuk siapa", p.Audience)
			d.field(ip, "Situasi/kebutuhan calon santri", p.Needs)
			d.field(ip, "Big Why", p.BigWhy)
			d.field(ip, "Manfaat", p.Benefits)
			d.field(ip, "Mekanisme/proses belajar", p.Method)
			d.field(ip, "Fakta/bukti", p.Evidence)
			d.field(ip, "Batasan klaim", p.Limitations)
			d.field(ip, "Kode paket terkait", strings.Join(p.PackageCodes, ", "))
		}
	case "media":
		for _, m := range s.Media {
			ip := d.item(root, m.Code)
			d.field(ip, "Kapan dikirim", m.Description)
			d.field(ip, "Caption", m.Caption)
			d.field(ip, "Berkas gambar", m.File)
		}
	case "lead_sources":
		for _, src := range []struct {
			label string
			r     LeadSourceRule
		}{{"Iklan CTWA", s.LeadSources.CTWA}, {"LPWA", s.LeadSources.LPWA}, {"Organik / lainnya", s.LeadSources.Other}} {
			ip := d.item(root, src.label)
			d.field(ip, "Edukasi dulu sebelum form", yesNo(src.r.EducateFirst))
			d.field(ip, "Minimal balasan edukasi", strconv.Itoa(src.r.MinTurns))
			d.field(ip, "Arahan tambahan", src.r.Guidance)
		}
		ip := d.item(root, "Teks pemicu LPWA")
		for _, t := range s.LeadSources.LPWATriggers {
			d.line(ip, "- "+t)
		}
	case "learning":
		d.scalar(root, "Catat balasan admin", yesNo(s.Learning.Capture))
		d.scalar(root, "Buat draft pelajaran otomatis", yesNo(s.Learning.AutoAnalyze))
		d.scalar(root, "Setiap kasus baru", strconv.Itoa(s.Learning.AutoAfter))
	case "admin_numbers":
		for _, n := range s.AdminNumbers {
			d.line(root, "- "+n)
		}
	case "enabled":
		d.scalar(root, fieldLabel[key], yesNo(s.Enabled))
	case "typing":
		d.scalar(root, fieldLabel[key], yesNo(s.Typing))
	case "pause_minutes":
		d.scalar(root, fieldLabel[key], fmt.Sprintf("%d menit", s.PauseMinutes))
	case "debounce_ms":
		d.scalar(root, fieldLabel[key], fmt.Sprintf("%d ms", s.DebounceMillis))
	case "rate_limit_per_hour":
		d.scalar(root, fieldLabel[key], strconv.Itoa(s.RateLimitPerHour))
	}
	return d.lines
}

type diffOp struct {
	op   byte // ' ', '+', '-'
	line docLine
}

// diffDocs compares two line lists (longest common subsequence after trimming
// the shared start and end). Very large changes fall back to "all removed,
// all added".
func diffDocs(a, b []docLine) []diffOp {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre].key() == b[pre].key() {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf].key() == b[len(b)-1-suf].key() {
		suf++
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	for i := 0; i < pre; i++ {
		ops = append(ops, diffOp{' ', b[i]})
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(ma)*len(mb) > diffMaxCells {
		for _, l := range ma {
			ops = append(ops, diffOp{'-', l})
		}
		for _, l := range mb {
			ops = append(ops, diffOp{'+', l})
		}
	} else {
		ka, kb := make([]string, len(ma)), make([]string, len(mb))
		for i, l := range ma {
			ka[i] = l.key()
		}
		for i, l := range mb {
			kb[i] = l.key()
		}
		n, m := len(ma), len(mb)
		// lcs[i][j] = LCS length of ka[i:], kb[j:], stored in one slice.
		lcs := make([]int32, (n+1)*(m+1))
		at := func(i, j int) int32 { return lcs[i*(m+1)+j] }
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if ka[i] == kb[j] {
					lcs[i*(m+1)+j] = at(i+1, j+1) + 1
				} else if x, y := at(i+1, j), at(i, j+1); x >= y {
					lcs[i*(m+1)+j] = x
				} else {
					lcs[i*(m+1)+j] = y
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && ka[i] == kb[j]:
				ops = append(ops, diffOp{' ', mb[j]})
				i++
				j++
			case j < m && (i == n || at(i, j+1) > at(i+1, j)):
				ops = append(ops, diffOp{'+', mb[j]})
				j++
			default:
				ops = append(ops, diffOp{'-', ma[i]})
				i++
			}
		}
	}
	for i := len(b) - suf; i < len(b); i++ {
		ops = append(ops, diffOp{' ', b[i]})
	}
	return ops
}

func samePath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// blocksOf groups consecutive changed lines that sit in the same place.
func blocksOf(prefix []string, ops []diffOp) ([]DiffBlock, bool) {
	var out []DiffBlock
	var cur *DiffBlock
	var curPath []string
	truncated := false
	flush := func() {
		if cur == nil {
			return
		}
		switch {
		case len(cur.Added) > 0 && len(cur.Removed) > 0:
			cur.Kind = "ubah"
		case len(cur.Added) > 0:
			cur.Kind = "tambah"
		default:
			cur.Kind = "hapus"
		}
		out = append(out, *cur)
		cur = nil
	}
	for _, o := range ops {
		if o.op == ' ' {
			flush()
			continue
		}
		if cur != nil && !samePath(curPath, o.line.path) {
			flush()
		}
		if cur == nil {
			if len(out) >= diffMaxBlocks {
				truncated = true
				break
			}
			curPath = o.line.path
			cur = &DiffBlock{Where: joinPath(prefix, o.line.path)}
		}
		list := &cur.Added
		if o.op == '-' {
			list = &cur.Removed
		}
		if len(*list) < diffMaxBlockLines {
			*list = append(*list, o.line.text)
		} else {
			cur.More++
			truncated = true
		}
	}
	flush()
	return out, truncated
}

// fullLines is the comparison with a few unchanged lines around each change.
func fullLines(ops []diffOp, maxLines int) ([]DiffLine, bool) {
	keep := make([]bool, len(ops))
	for i, o := range ops {
		if o.op == ' ' {
			continue
		}
		for k := i - diffContext; k <= i+diffContext; k++ {
			if k >= 0 && k < len(ops) {
				keep[k] = true
			}
		}
	}
	var out []DiffLine
	var lastPath []string
	skipped := false
	for i, o := range ops {
		if !keep[i] {
			skipped = true
			continue
		}
		if len(out) >= maxLines {
			return out, true
		}
		gap := skipped
		if gap {
			out = append(out, DiffLine{Op: "~"})
		}
		if len(o.line.path) > 0 && (gap || lastPath == nil || !samePath(lastPath, o.line.path)) {
			out = append(out, DiffLine{Op: "@", Text: strings.Join(o.line.path, " › ")})
		}
		skipped = false
		lastPath = o.line.path
		if lastPath == nil {
			lastPath = []string{}
		}
		out = append(out, DiffLine{Op: string(o.op), Text: o.line.text})
	}
	if skipped && len(out) > 0 {
		out = append(out, DiffLine{Op: "~"})
	}
	return out, false
}

// diffSettings compares a and b field by field. maxLines limits the full
// comparison of each field.
func diffSettings(a, b Settings, maxLines int) []FieldDiff {
	out := []FieldDiff{}
	for _, k := range changedFields(a, b) {
		ops := diffDocs(fieldDoc(k, a), fieldDoc(k, b))
		prefix := []string{fieldName(k)}
		blocks, t1 := blocksOf(prefix, ops)
		if len(blocks) == 0 {
			// Only something the line view does not show changed (e.g. order
			// of items with the same text, or bookkeeping of an image).
			continue
		}
		lines, t2 := fullLines(ops, maxLines)
		out = append(out, FieldDiff{Key: k, Name: fieldName(k), Blocks: blocks, Lines: lines, Truncated: t1 || t2})
	}
	return out
}
