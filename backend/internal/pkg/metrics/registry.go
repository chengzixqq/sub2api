// Package metrics exposes a process-local registry of explicitly registered
// series. Register handles with fixed labels once, then update those handles.
package metrics

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

var Default Registry

type Labels map[string]string

type Counter struct{ value atomic.Uint64 }

func (c *Counter) Add(n uint64)  { c.value.Add(n) }
func (c *Counter) Inc()          { c.Add(1) }
func (c *Counter) Value() uint64 { return c.value.Load() }

type Gauge struct{ bits atomic.Uint64 }

func (g *Gauge) Set(v float64)  { g.bits.Store(math.Float64bits(v)) }
func (g *Gauge) Value() float64 { return math.Float64frombits(g.bits.Load()) }

// Histogram accepts finite observations (including ratios) and snapshots
// count, sum and cumulative buckets under one lock.
type Histogram struct {
	mu     sync.Mutex
	count  uint64
	sum    float64
	bounds []float64
	bins   []uint64
}

func (h *Histogram) Observe(v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.count++
	h.sum += v
	if i := sort.SearchFloat64s(h.bounds, v); i < len(h.bins) {
		h.bins[i]++
	}
}

// ObserveRatio records a defined, finite quotient. Zero numerators are valid.
func (h *Histogram) ObserveRatio(numerator, denominator float64) {
	if denominator != 0 && !math.IsInf(denominator, 0) {
		h.Observe(numerator / denominator)
	}
}

type Bucket struct {
	UpperBound float64 `json:"upper_bound"`
	Count      uint64  `json:"count"`
}
type Distribution struct {
	Count   uint64   `json:"count"`
	Sum     float64  `json:"sum"`
	Buckets []Bucket `json:"buckets"`
}

func (h *Histogram) snapshot() *Distribution {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := &Distribution{Count: h.count, Sum: h.sum, Buckets: make([]Bucket, len(h.bounds))}
	var cumulative uint64
	for i, upper := range h.bounds {
		cumulative += h.bins[i]
		d.Buckets[i] = Bucket{upper, cumulative}
	}
	return d
}

// Sample represents one series. Histogram buckets in JSON are finite, with
// Count also giving the inclusive +Inf bucket used in Prometheus exposition.
type Sample struct {
	Name      string        `json:"name"`
	Type      string        `json:"type"`
	Labels    Labels        `json:"labels,omitempty"`
	Value     float64       `json:"value"`
	Histogram *Distribution `json:"histogram,omitempty"`
}
type Snapshot []Sample

type family struct {
	kind   string
	keys   []string
	bounds []float64
	series map[string]func() Sample
}

// Registry is ready to use at its zero value. Conflicting or invalid
// descriptors are programming errors and panic at registration.
type Registry struct {
	mu       sync.RWMutex
	families map[string]*family
}

var identifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (r *Registry) register(name, kind string, labels Labels, bounds []float64, read func(*Sample)) {
	if !identifier.MatchString(name) {
		panic("invalid metric name: " + name)
	}
	keys := slices.Sorted(maps.Keys(labels))
	for _, key := range keys {
		if !identifier.MatchString(key) || strings.HasPrefix(key, "__") || kind == "histogram" && key == "le" {
			panic("invalid metric label: " + key)
		}
	}
	labels = maps.Clone(labels)
	id := formatLabels(labels)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.families == nil {
		r.families = make(map[string]*family)
	}
	f := r.families[name]
	if f == nil {
		for _, suffix := range []string{"_count", "_sum", "_bucket"} {
			base, isSample := strings.CutSuffix(name, suffix)
			if kind == "histogram" && r.families[name+suffix] != nil || isSample && r.families[base] != nil && r.families[base].kind == "histogram" {
				panic("conflicting histogram sample name: " + name)
			}
		}
		f = &family{kind: kind, keys: keys, bounds: slices.Clone(bounds), series: make(map[string]func() Sample)}
		r.families[name] = f
	}
	if f.kind != kind || !slices.Equal(f.keys, keys) || !slices.Equal(f.bounds, bounds) || f.series[id] != nil {
		panic("conflicting metric registration: " + name)
	}
	f.series[id] = func() Sample {
		s := Sample{Name: name, Type: kind, Labels: maps.Clone(labels)}
		read(&s)
		return s
	}
}
func (r *Registry) Counter(name string, labels Labels) *Counter {
	c := new(Counter)
	r.register(name, "counter", labels, nil, func(s *Sample) { s.Value = float64(c.Value()) })
	return c
}
func (r *Registry) Gauge(name string, labels Labels) *Gauge {
	g := new(Gauge)
	r.register(name, "gauge", labels, nil, func(s *Sample) { s.Value = g.Value() })
	return g
}
func (r *Registry) Histogram(name string, labels Labels, bounds []float64) *Histogram {
	for i, b := range bounds {
		if math.IsNaN(b) || math.IsInf(b, 0) || i > 0 && bounds[i-1] >= b {
			panic("invalid histogram bounds: " + name)
		}
	}
	h := &Histogram{bounds: slices.Clone(bounds), bins: make([]uint64, len(bounds))}
	r.register(name, "histogram", labels, h.bounds, func(s *Sample) { s.Histogram = h.snapshot() })
	return h
}
func (r *Registry) Snapshot() Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := Snapshot{}
	for _, name := range slices.Sorted(maps.Keys(r.families)) {
		f := r.families[name]
		for _, id := range slices.Sorted(maps.Keys(f.series)) {
			out = append(out, f.series[id]())
		}
	}
	return out
}

var escapeLabel = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")

func formatLabels(labels Labels) string {
	if len(labels) == 0 {
		return ""
	}
	parts := make([]string, 0, len(labels))
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		parts = append(parts, key+`="`+escapeLabel.Replace(labels[key])+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (snap Snapshot) Prometheus() string {
	var b strings.Builder
	// Keep all samples of a family together when combining collected snapshots.
	ordered := slices.Clone(snap)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	var previous string
	for _, s := range ordered {
		if s.Name != previous {
			fmt.Fprintf(&b, "# TYPE %s %s\n", s.Name, s.Type)
			previous = s.Name
		}
		labels := formatLabels(s.Labels)
		if s.Histogram == nil {
			fmt.Fprintf(&b, "%s%s %s\n", s.Name, labels, formatFloat(s.Value))
			continue
		}
		d := s.Histogram
		bucketLabels := make(Labels, len(s.Labels)+1)
		maps.Copy(bucketLabels, s.Labels)
		for _, bucket := range d.Buckets {
			bucketLabels["le"] = formatFloat(bucket.UpperBound)
			fmt.Fprintf(&b, "%s_bucket%s %d\n", s.Name, formatLabels(bucketLabels), bucket.Count)
		}
		bucketLabels["le"] = "+Inf"
		fmt.Fprintf(&b, "%s_bucket%s %d\n", s.Name, formatLabels(bucketLabels), d.Count)
		fmt.Fprintf(&b, "%s_sum%s %s\n%s_count%s %d\n", s.Name, labels, formatFloat(d.Sum), s.Name, labels, d.Count)
	}
	return b.String()
}
func formatFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// Counters registers all allowed values of a label at startup. Incoming
// request data can only select a pre-existing handle.
func (r *Registry) Counters(name, label string, values ...string) map[string]*Counter {
	counters := make(map[string]*Counter, len(values))
	for _, v := range values {
		counters[v] = r.Counter(name, Labels{label: v})
	}
	return counters
}
