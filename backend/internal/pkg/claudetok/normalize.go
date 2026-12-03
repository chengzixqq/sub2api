// Ported from ctok normalize.py by Sander Land, MIT license.
package claudetok

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	bow       rune = 0xfdd0
	eow       rune = 0xfdd1
	pad       rune = 0xfdd2
	shift     rune = 0xfdd3
	caps      rune = 0xfdd4
	human     rune = 0xfdd5
	assistant rune = 0xfdd6
)
const (
	wordy = iota
	hard
	digit
	punct
	space
	stray
	turn
)

type run struct {
	kind int
	body []rune
}

var namespace = regexp.MustCompile(`(?i)</?/?antml:(?:/?antml:)*[^<>]`)
var turns = regexp.MustCompile(`(?i)\n\n(?:human|assistant):`)

var propertyTable = buildPropertyTable()

func buildPropertyTable() [65536]uint16 {
	var table [65536]uint16
	for _, entry := range properties {
		for ch := entry.lo; ch <= entry.hi; ch++ {
			table[ch] = entry.flags
		}
	}
	return table
}
func prop(c rune) uint16 {
	if c < 0 || c >= 0x10000 {
		return 0
	}
	return propertyTable[c]
}

func has(c rune, flag uint16) bool { return prop(c)&flag != 0 }
func isNew(c rune) bool {
	return c >= 0x019b && strings.ContainsRune("ᲉᲊꟋɤꟌꟍꟚꟛꟜƛ", c)
}
func lower(c rune) rune {
	switch c {
	case 'ϴ':
		return c
	case '\u1c89':
		return '\u1c8a'
	case '\ua7cb':
		return '\u0264'
	case '\ua7cc':
		return '\ua7cd'
	case '\ua7da':
		return '\ua7db'
	case '\ua7dc':
		return '\u019b'
	}
	return unicode.ToLower(c)
}
func upper(c rune) bool {
	return c != 'ϴ' && ((isNew(c) && lower(c) != c) || (has(c, 512) && lower(c) != c))
}
func lowerCase(c rune) bool { return has(c, 1024) || strings.ContainsRune("ᲊɤꟍꟛƛ", c) }
func prepare(text string, f Family) []rune {
	text = namespace.ReplaceAllStringFunc(text, func(s string) string {
		prefix := "<"
		if len(s) > 1 && s[1] == '/' {
			prefix += "/"
		}
		r := []rune(s)
		return prefix + string(r[len(r)-1])
	})
	var out []rune
	if f != FamilyV48 {
		last := 0
		for _, match := range turns.FindAllStringIndex(text, -1) {
			out = append(out, normalizePart(text[last:match[0]+2], f)...)
			if strings.EqualFold(text[match[0]+2:match[1]-1], "human") {
				out = append(out, human)
			} else {
				out = append(out, assistant)
			}
			last = match[1]
		}
		text = text[last:]
	}
	return append(out, normalizePart(text, f)...)
}
func normalizePart(text string, f Family) []rune {
	text = norm.NFC.String(strings.ToValidUTF8(text, "�"))
	text = strings.ReplaceAll(text, "\u0e4d\u0e32", "\u0e33")
	out := make([]rune, 0, len(text))
	for _, c := range text {
		if c >= 1 && c <= 8 || c >= 11 && c <= 31 || c >= 0x7f && c <= 0x9f || c >= 0xe000 && c <= 0xf8ff {
			continue
		}
		if c == 0 || c == 0xa0 || c == 0x1680 || c >= 0x2000 && c <= 0x200a || c == 0x2028 || c == 0x2029 || c == 0x202f || c == 0x205f {
			c = ' '
		}
		if f == FamilyV3 {
			switch c {
			case '‘', '’':
				c = '\''
			case '“', '”':
				c = '"'
			}
		}
		if c >= bow && c <= assistant {
			c = 0xe000 + (c - bow)
		}
		out = append(out, c)
	}
	return out
}
func hardCP(c rune) bool {
	return c >= 0x10000 || c >= 0x4e00 && c <= 0x9fff || c >= 0x3400 && c <= 0x4dbf || c >= 0xf900 && c <= 0xfaff || c >= 0xac00 && c <= 0xd7a3 || c >= 0x3005 && strings.ContainsRune("々〆〱〲〳〴〵〻〼", c)
}
func selector(c rune) bool { return c >= 0xfe00 && c <= 0xfe0f }
func classify(c rune) int {
	if c == human || c == assistant {
		return turn
	}
	if isNew(c) {
		return wordy
	}
	if has(c, 32) || strings.ContainsRune("\t\n\r\f\v", c) {
		return space
	}
	if c >= 0x16ee && c <= 0x16f0 || c >= 0x2160 && c <= 0x2188 || c >= 0x24b6 && c <= 0x24e9 || c >= 0xa6e6 && c <= 0xa6ef {
		return wordy
	}
	if has(c, 64) && (c < 128 || c >= 0x660 && c <= 0x669 || c >= 0x6f0 && c <= 0x6f9) {
		return digit
	}
	if c < 128 && has(c, 8) || strings.ContainsRune("—»«•°„–−£§€…√→（№†└│།·─═█", c) {
		return punct
	}
	if selector(c) {
		return hard
	}
	if has(c, 2) {
		if c < 0x10000 && has(c, 4) {
			return wordy
		}
		return hard
	}
	if has(c, 1) && !hardCP(c) {
		return wordy
	}
	return hard
}
func separator(c rune) bool { return c < 0x10000 && has(c, 2) && !selector(c) && !has(c, 4) }
func strayMark(c rune) bool {
	if c == 0x711 || c >= 0x730 && c <= 0x73f {
		return false
	}
	return has(c, 256) && !separator(c)
}
func digitBorder(c rune) bool { return c < 0x10000 && (has(c, 128) || has(c, 64) && c >= 128) }
func marksPunct(c rune) bool {
	if c >= 0xe000 && c <= 0xe006 {
		c = 0xfdd0 + c - 0xe000
	}
	if c >= 0x10000 || isNew(c) || c >= 0xd7a4 && c <= 0xd7af {
		return false
	}
	ideographic := c >= 0x3001 && c <= 0x303f && (has(c, 8) || has(c, 2) || strings.ContainsRune("〄〒〓〠〶〷〾〿", c))
	return !ideographic && (separator(c) || has(c, 8) || has(c, 16))
}
func hardKind(c rune) int {
	if marksPunct(c) {
		return punct
	}
	if digitBorder(c) {
		return digit
	}
	return wordy
}
func runs(text []rune) []run {
	if len(text) == 0 {
		return nil
	}
	out := make([]run, 0)
	start := 0
	kind := classify(text[0])
	if kind == wordy && strayMark(text[0]) {
		kind = stray
	}
	for i := 1; i < len(text); i++ {
		k := classify(text[i])
		if kind == stray && k == wordy && strayMark(text[i]) || k == kind {
			continue
		}
		out = append(out, run{kind, text[start:i]})
		start = i
		if k == wordy && strayMark(text[i]) && kind != wordy {
			kind = stray
		} else {
			kind = k
		}
	}
	out = append(out, run{kind, text[start:]})
	split := make([]run, 0, len(out))
	for _, r := range out {
		if r.kind == turn {
			split = append(split, run{punct, append(append([]rune{}, r.body...), ':')})
			continue
		}
		if r.kind != hard || len(r.body) == 1 {
			split = append(split, r)
			continue
		}
		start = 0
		k := hardKind(r.body[0])
		for i := 1; i < len(r.body); i++ {
			next := hardKind(r.body[i])
			if selector(r.body[i]) || next == k {
				continue
			}
			split = append(split, run{hard, r.body[start:i]})
			start = i
			k = next
		}
		split = append(split, run{hard, r.body[start:]})
	}
	return split
}
func markCase(body []rune, f Family, head bool) []rune {
	if head {
		return body
	}
	special := false
	for _, c := range body {
		if c == 'İ' || c == 'ẞ' {
			special = true
		}
	}
	if special {
		if upper(body[0]) && body[0] != 'İ' && body[0] != 'ẞ' {
			for _, c := range body[1:] {
				if c != 'İ' && c != 'ẞ' && upper(c) {
					return body
				}
			}
			out := []rune{shift}
			for _, c := range body {
				if c == 'İ' || c == 'ẞ' {
					out = append(out, c)
				} else {
					out = append(out, lower(c))
				}
			}
			return out
		}
		return body
	}
	allUpper := false
	unlowerable := false
	allCasedUpper := true
	for _, c := range body {
		u := upper(c)
		l := lowerCase(c)
		if u {
			allUpper = true
		}
		if l {
			allCasedUpper = false
		}
		if (isNew(c) || has(c, 1) || has(c, 2)) && !l && (!u || lower(c) == c) {
			unlowerable = true
		}
	}
	if f == FamilyV3 && len(body) >= 4 && allUpper && allCasedUpper && !unlowerable {
		out := []rune{caps}
		for _, c := range body {
			out = append(out, lower(c))
		}
		return out
	}
	if !upper(body[0]) {
		return body
	}
	for _, c := range body[1:] {
		if upper(c) {
			return body
		}
	}
	out := []rune{shift}
	for _, c := range body {
		out = append(out, lower(c))
	}
	return out
}
func hardBow(body []rune) bool {
	return len(body) > 0 && (selector(body[0]) || marksPunct(body[0]) || digitBorder(body[0]))
}
func hardEow(body []rune) bool {
	return len(body) > 0 && (selector(body[len(body)-1]) || marksPunct(body[len(body)-1]) || digitBorder(body[len(body)-1]))
}
func opensWord(rs []run, i int) bool {
	return len(rs[i].body) == 1 && rs[i].body[0] == '\'' && i+1 < len(rs) && (rs[i+1].kind == wordy || rs[i+1].kind == stray)
}
func contraction(rs []run, i int) bool {
	if i == 0 || rs[i-1].kind != punct || len(rs[i-1].body) != 1 || rs[i-1].body[0] != '\'' {
		return false
	}
	switch string(rs[i].body) {
	case "s", "t", "d", "m", "ll", "re", "ve":
	default:
		return false
	}
	return i < 2 || (rs[i-2].kind != punct && !hardEow(rs[i-2].body))
}

func markedStream(text []rune, rawSpace bool, f Family) []rune {
	for len(text) > 0 && text[len(text)-1] == '\n' {
		text = text[:len(text)-1]
	}
	frame := f != FamilyV48
	if frame && rawSpace && len(text) > 0 && text[0] == ' ' && (len(text) == 1 || text[1] != ' ') {
		text = text[1:]
	}
	rs := runs(text)
	if len(rs) == 0 {
		if frame {
			return []rune{bow}
		}
		return nil
	}
	borders := func(i, side int) bool {
		j := i + side
		if j < 0 {
			return frame
		}
		if j >= len(rs) || rs[j].kind != space {
			return false
		}
		b := rs[j].body
		if side < 0 {
			return b[len(b)-1] == ' '
		}
		return b[0] == ' ' && (len(b) == 1 || b[1] != ' ')
	}
	out := make([]rune, 0, len(text)+len(rs)*2)
	first := rs[0]
	quote := opensWord(rs, 0)
	own := !quote && (first.kind == wordy || first.kind == punct || first.kind == stray || hardBow(first.body) || first.kind == space && first.body[0] == ' ')
	if !own && frame {
		if quote {
			out = append(out, ' ')
		} else {
			out = append(out, bow)
		}
	}
	for i, r := range rs {
		switch {
		case r.kind == wordy:
			fused := i > 0 && rs[i-1].kind == stray
			body := markCase(r.body, f, fused)
			if len(body) > 0 && (body[0] == shift || body[0] == caps) {
				out = append(out, body[0])
				body = body[1:]
			}
			if !fused && !contraction(rs, i) {
				out = append(out, bow)
			}
			out = append(out, body...)
			out = append(out, eow)
		case r.kind == stray:
			out = append(out, bow)
			out = append(out, r.body...)
			if i+1 >= len(rs) || rs[i+1].kind != wordy {
				out = append(out, eow)
			}
		case r.kind == punct || hardBow(r.body) || hardEow(r.body):
			if borders(i, -1) && !opensWord(rs, i) && (r.kind == punct || hardBow(r.body)) {
				out = append(out, bow)
			}
			out = append(out, r.body...)
			if borders(i, 1) && (r.kind == punct || hardEow(r.body)) {
				out = append(out, eow)
			}
		default:
			out = append(out, r.body...)
		}
	}
	// Drop the seam space after an end marker when a following word starts.
	seam := make([]rune, 0, len(out))
	for i := 0; i < len(out); i++ {
		if out[i] == ' ' && i >= 2 && out[i-1] == eow {
			j := i + 1
			for j < len(out) && (out[j] == shift || out[j] == caps) {
				j++
			}
			if j < len(out) && out[j] == bow {
				continue
			}
		}
		seam = append(seam, out[i])
	}
	return seam
}
