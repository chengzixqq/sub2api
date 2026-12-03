// Package claudetok ports ctok by Sander Land, MIT license.
package claudetok

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

type Family string

const (
	FamilyV3  Family = "v3"
	FamilyV47 Family = "v4.7"
	FamilyV48 Family = "v4.8"
)

var modelName = regexp.MustCompile(`(?:^|[./])claude-(?:(3)(?:[.-]|$)|(opus|sonnet|haiku|fable|mythos)-(3|4|5)(?:[.-]([0-9]+))?(?:[.@:-]|$))`)

func modelVersion(model string) []string {
	name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(model)), "[1m]")
	return modelName.FindStringSubmatch(name)
}

// FamiliesForModel identifies known Claude model versions, or returns all families.
func FamiliesForModel(model string) []Family {
	if f, ok := knownFamily(modelVersion(model)); ok {
		return []Family{f}
	}
	return []Family{FamilyV3, FamilyV47, FamilyV48}
}

func knownFamily(m []string) (Family, bool) {
	if len(m) == 0 {
		return "", false
	}
	if m[1] == "3" || m[3] == "3" {
		return FamilyV3, true
	}
	if m[3] == "5" {
		return FamilyV48, true
	}
	switch m[4] {
	case "", "0", "1", "2", "3", "4", "5", "6":
		return FamilyV3, true
	case "7":
		if m[2] == "opus" {
			return FamilyV47, true
		}
	case "8":
		if m[2] == "opus" {
			return FamilyV48, true
		}
	}
	// A date can occupy the minor-version position on unversioned 4.x names.
	if len(m[4]) >= 8 {
		return FamilyV3, true
	}
	return "", false
}

// FamilyForModel selects one vocabulary for local estimates. Unknown versions
// use the newest available vocabulary.
func FamilyForModel(model string) Family {
	if f, ok := knownFamily(modelVersion(model)); ok {
		return f
	}
	return FamilyV48
}

type MessageRules struct {
	Family         Family
	Frame          int
	trimUserSystem bool
}

// MessageRulesForModel describes the observed single-user-message frame.
// The newer 5.x frames use the Opus 5 baseline plus two tokens.
func MessageRulesForModel(model string) MessageRules {
	m := modelVersion(model)
	f, ok := knownFamily(m)
	if !ok {
		f = FamilyV48
	}
	r := MessageRules{Family: f, Frame: messageFrame(f)}
	if len(m) > 0 && m[3] == "5" {
		minor := m[4]
		if len(minor) >= 8 {
			minor = ""
		}
		r.trimUserSystem = m[2] == "opus" && (minor == "" || minor == "0")
		if minor == "5" && (m[2] == "opus" || m[2] == "sonnet" || m[2] == "haiku") || minor == "1" && m[2] == "fable" {
			r.Frame += 2
		}
	}
	return r
}

func (r MessageRules) Text(role, text string) string {
	if r.trimUserSystem && (role == "system" || role == "user") {
		return strings.TrimRight(text, " \t\r\n\v\f")
	}
	return text
}

//go:embed pieces_v3.json.gz
var dataV3 []byte

//go:embed pieces_v4_7.json.gz
var dataV47 []byte

type edge struct {
	ch    rune
	child uint32
}
type node struct {
	start, end uint32
	terminal   bool
}
type vocabulary struct {
	nodes    []node
	edges    []edge
	prefixes map[string]struct{}
}
type loadState struct {
	once  sync.Once
	vocab *vocabulary
	err   error
}

var v3, v47 loadState

func getVocabulary(f Family) (*vocabulary, error) {
	var state *loadState
	var data []byte
	switch f {
	case FamilyV3:
		state, data = &v3, dataV3
	case FamilyV47, FamilyV48:
		state, data = &v47, dataV47
	default:
		return nil, fmt.Errorf("unknown tokenizer family %q", f)
	}
	state.once.Do(func() { state.vocab, state.err = loadVocabulary(data) })
	return state.vocab, state.err
}
func loadVocabulary(data []byte) (*vocabulary, error) {
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = z.Close() }()
	raw, err := io.ReadAll(z)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Pieces       []string `json:"pieces"`
		Contractions []string `json:"contractions"`
		Prefixes     []string `json:"prefixes"`
	}
	if err = json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	type key struct {
		parent uint32
		ch     rune
	}
	links := make(map[key]uint32)
	nodes := []node{{}}
	insert := func(s string) {
		chars := []rune(s)
		var at uint32
		for i := len(chars) - 1; i >= 0; i-- {
			k := key{at, chars[i]}
			next, ok := links[k]
			if !ok {
				next = uint32(len(nodes))
				links[k] = next
				nodes = append(nodes, node{})
			}
			at = next
		}
		nodes[at].terminal = true
	}
	for _, p := range doc.Pieces {
		parsed, err := parsePiece(p)
		if err != nil {
			return nil, err
		}
		insert(parsed)
	}
	for _, p := range doc.Contractions {
		insert(p + string(eow))
	}
	type item struct {
		parent uint32
		edge   edge
	}
	items := make([]item, 0, len(links))
	for k, v := range links {
		items = append(items, item{k.parent, edge{k.ch, v}})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].parent != items[j].parent {
			return items[i].parent < items[j].parent
		}
		return items[i].edge.ch < items[j].edge.ch
	})
	edges := make([]edge, len(items))
	for i, it := range items {
		edges[i] = it.edge
		if i == 0 || items[i-1].parent != it.parent {
			nodes[it.parent].start = uint32(i)
		}
		nodes[it.parent].end = uint32(i + 1)
	}
	prefixes := make(map[string]struct{}, len(doc.Prefixes))
	for _, p := range doc.Prefixes {
		b, err := hex.DecodeString(p)
		if err != nil {
			return nil, err
		}
		prefixes[string(b)] = struct{}{}
	}
	return &vocabulary{nodes, edges, prefixes}, nil
}
func parsePiece(s string) (string, error) {
	atoms := map[string]rune{"bow": bow, "eow": eow, "shift": shift, "caps": caps, "human": human, "assistant": assistant}
	var out strings.Builder
	for len(s) > 0 {
		if strings.HasPrefix(s, "⟨") {
			end := strings.Index(s, "⟩")
			if end >= 0 {
				atom := s[len("⟨"):end]
				if r, ok := atoms[atom]; ok {
					_, _ = out.WriteRune(r)
					s = s[end+len("⟩"):]
					continue
				}
				if strings.HasPrefix(atom, "0x") && len(atom) == 4 {
					b, err := hex.DecodeString(atom[2:])
					if err != nil {
						return "", err
					}
					_, _ = out.Write(b)
					s = s[end+len("⟩"):]
					continue
				}
			}
		}
		r, n := utf8.DecodeRuneInString(s)
		_, _ = out.WriteRune(r)
		s = s[n:]
	}
	if !utf8.ValidString(out.String()) {
		return "", fmt.Errorf("invalid vocabulary piece")
	}
	return out.String(), nil
}
func (v *vocabulary) next(at uint32, ch rune) (uint32, bool) {
	n := v.nodes[at]
	edges := v.edges[n.start:n.end]
	low, high := 0, len(edges)
	for low < high {
		mid := int(uint(low+high) >> 1)
		if edges[mid].ch < ch {
			low = mid + 1
		} else {
			high = mid
		}
	}
	i := low
	if i < len(edges) && edges[i].ch == ch {
		return edges[i].child, true
	}
	return 0, false
}
func (v *vocabulary) cost(ch rune) int {
	if ch < 128 {
		return 1
	}
	if ch >= bow && ch <= assistant && ch != pad {
		return 1
	}
	if ch >= 0xe000 && ch <= 0xe006 {
		ch = 0xfdd0 + (ch - 0xe000)
	}
	b := []byte(string(ch))
	for i := len(b) - 1; i > 0; i-- {
		if _, ok := v.prefixes[string(b[:i])]; ok {
			return 1 + len(b) - i
		}
	}
	return len(b)
}
func (v *vocabulary) tile(s []rune) int {
	best := make([]int, len(s)+1)
	for i := 0; i < len(s); i++ {
		best[i] = int(^uint(0) >> 1)
	}
	for end := len(s); end > 0; end-- {
		start := end - 1
		at, ok := v.next(0, s[start])
		c := v.cost(s[start])
		if ok && v.nodes[at].terminal {
			c = 1
		}
		if best[end]+c < best[start] {
			best[start] = best[end] + c
		}
		if !ok {
			continue
		}
		for start = end - 2; start >= 0; start-- {
			at, ok = v.next(at, s[start])
			if !ok {
				break
			}
			if v.nodes[at].terminal && best[end]+1 < best[start] {
				best[start] = best[end] + 1
			}
		}
	}
	return best[0]
}

// CountText counts the ctok content component, including its frame-dependent stream rules.
func CountText(text string, f Family) (int, error) {
	v, err := getVocabulary(f)
	if err != nil {
		return 0, err
	}
	prepared := prepare(text, f)
	tail := 0
	for tail < len(prepared) && prepared[len(prepared)-1-tail] == '\n' {
		tail++
	}
	stream := markedStream(prepared, strings.HasPrefix(text, " "), f)
	count := v.tile(stream)
	if tail > 0 {
		count += v.tile([]rune(strings.Repeat("\n", tail+2))) - 1
	}
	return count, nil
}

// CountMessage counts one user message with ctok's frame.
func CountMessage(text string, f Family) (int, error) {
	n, err := CountText(text, f)
	if err != nil {
		return 0, err
	}
	return n + messageFrame(f), nil
}

func messageFrame(f Family) int {
	switch f {
	case FamilyV3:
		return 7
	case FamilyV47:
		return 11
	default:
		return 6
	}
}

// CountTextMax counts with all families selected for model and returns the maximum.
func CountTextMax(text, model string) (int, error) {
	max := 0
	for _, f := range FamiliesForModel(model) {
		n, err := CountText(text, f)
		if err != nil {
			return 0, err
		}
		if n > max {
			max = n
		}
	}
	return max, nil
}
