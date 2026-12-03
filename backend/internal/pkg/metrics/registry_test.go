package metrics

import (
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRegistryConcurrentSnapshotAndExposition(t *testing.T) {
	var r Registry
	labels := Labels{"platform": "x\"\n\\", "route": "a"}
	c := r.Counter("requests_total", labels)
	g := r.Gauge("queue_depth", nil)
	h := r.Histogram("usage_ratio", labels, []float64{0.5, 1})
	labels["route"] = "changed"
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Go(func() {
		<-start
		for range 100 {
			for _, sample := range r.Snapshot() {
				d := sample.Histogram
				if d != nil && (d.Buckets[1].Count != d.Count || d.Sum != float64(d.Count)*0.75) {
					t.Errorf("inconsistent concurrent histogram: %+v", d)
					return
				}
			}
		}
	})
	for range 20 {
		wg.Go(func() {
			<-start
			for range 50 {
				c.Inc()
				h.Observe(0.75)
			}
		})
	}
	close(start)
	wg.Wait()
	g.Set(-2.5)
	h.Observe(1.5)
	s := r.Snapshot()
	out := s.Prometheus()
	for _, line := range []string{
		"# TYPE requests_total counter", `requests_total{platform="x\"\n\\",route="a"} 1000`,
		"# TYPE queue_depth gauge", "queue_depth -2.5",
		"# TYPE usage_ratio histogram",
		`usage_ratio_bucket{le="0.5",platform="x\"\n\\",route="a"} 0`,
		`usage_ratio_bucket{le="1",platform="x\"\n\\",route="a"} 1000`,
		`usage_ratio_bucket{le="+Inf",platform="x\"\n\\",route="a"} 1001`,
		`usage_ratio_count{platform="x\"\n\\",route="a"} 1001`,
		`usage_ratio_sum{platform="x\"\n\\",route="a"} 751.5`,
	} {
		require.Contains(t, strings.Split(out, "\n"), line)
	}
	c.Inc()
	require.Equal(t, out, s.Prometheus())
	require.Equal(t, uint64(1001), c.Value())
}

func TestRegistryRejectsConflictingSeries(t *testing.T) {
	var r Registry
	r.Counter("events_total", Labels{"reason": "a"})
	r.Counter("events_total", Labels{"reason": "b"})
	require.Panics(t, func() { r.Counter("events_total", Labels{"reason": "a"}) })
	require.Panics(t, func() { r.Counter("events_total", Labels{"id": "1"}) })
	require.Panics(t, func() { r.Gauge("events_total", Labels{"reason": "c"}) })
	require.Panics(t, func() { r.Histogram("ratio", nil, []float64{1, 0}) })
}

func TestMinuteCountsWindowRotation(t *testing.T) {
	var w MinuteCounts
	start := time.Unix(6000, 0)
	w.Record(start.Add(-time.Second))
	w.Record(start)
	w.Record(start.Add(59 * time.Second))
	w.Record(start.Add(time.Minute))
	require.Equal(t, uint64(2), w.Count(start, start.Add(time.Minute)))
	w.Record(start.Add(62 * time.Minute))
	w.Record(start)
	require.Zero(t, w.Count(start, start.Add(time.Minute)))
	require.Equal(t, uint64(1), w.Count(start.Add(62*time.Minute), start.Add(63*time.Minute)))
}

func TestMinuteCountsRetainsWindowAcrossEvaluatorTick(t *testing.T) {
	var w MinuteCounts
	start := time.Unix(6000, 0)
	end := start.Add(time.Hour)
	w.Record(start)
	// A rule near the end of an evaluation still uses the run's original end.
	w.Record(start.Add(61 * time.Minute))
	require.Equal(t, uint64(1), w.Count(start, end))
}

func TestRegistryReservesHistogramSampleNames(t *testing.T) {
	var r Registry
	r.Histogram("ratio", Labels{"platform": "a"}, []float64{1})
	require.Panics(t, func() { r.Histogram("ratio", Labels{"platform": "b"}, []float64{2}) })
	for _, name := range []string{"ratio_count", "ratio_sum", "ratio_bucket"} {
		require.Panics(t, func() { r.Counter(name, nil) })
	}
	r.Gauge("duration_sum", nil)
	require.Panics(t, func() { r.Histogram("duration", nil, []float64{1}) })
}

func TestHistogramRatioSkipsUndefinedObservations(t *testing.T) {
	var r Registry
	h := r.Histogram("usage_ratio", Labels{"platform": "example"}, []float64{0, .5, 1})
	h.ObserveRatio(3, 4)
	h.ObserveRatio(0, 2)
	h.ObserveRatio(1, 0)
	h.ObserveRatio(5, math.Inf(1))
	h.ObserveRatio(math.NaN(), 1)
	d := r.Snapshot()[0].Histogram
	require.Equal(t, uint64(2), d.Count)
	require.Equal(t, .75, d.Sum)
	require.Equal(t, []Bucket{{0, 1}, {.5, 1}, {1, 2}}, d.Buckets)
}

func TestMinuteCountsConcurrentRecordAndAllocations(t *testing.T) {
	var w MinuteCounts
	at := time.Unix(12000, 0)
	const workers, events = 32, 10000
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < events; j++ {
				w.Record(at)
			}
		}()
	}
	close(start)
	wg.Wait()
	require.Equal(t, uint64(workers*events), w.Count(at, at.Add(time.Minute)))
	require.Zero(t, testing.AllocsPerRun(1000, func() { w.Record(at) }))
}

func TestMinuteCountsCompletedMinuteWindows(t *testing.T) {
	var w MinuteCounts
	start := time.Unix(12000, 0)
	for i := 0; i < 61; i++ {
		w.Record(start.Add(time.Duration(i) * time.Minute))
	}
	end := start.Add(60 * time.Minute)
	for _, minutes := range []int{1, 5, 60} {
		require.Equal(t, uint64(minutes), w.Count(end.Add(-time.Duration(minutes)*time.Minute), end))
	}
}

func TestMinuteCountsConcurrentRotationKeepsEveryEvent(t *testing.T) {
	var w MinuteCounts
	old := time.Unix(12000, 0)
	w.Record(old)
	// 62 minutes later the same bucket is reused for a new minute.
	at := old.Add(62 * time.Minute)
	const workers, events = 32, 2000
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < events; j++ {
				w.Record(at)
			}
		}()
	}
	close(start)
	wg.Wait()
	require.Equal(t, uint64(workers*events), w.Count(at, at.Add(time.Minute)))
	require.Zero(t, w.Count(old, old.Add(time.Minute)))
}

func TestMinuteCountsSaturatesWithoutCorruptingMinute(t *testing.T) {
	var w MinuteCounts
	at := time.Unix(12000, 0)
	b := &w.buckets[uint64(at.Unix()/60)%uint64(len(w.buckets))]
	b.Store(uint64(at.Unix()/60)<<minuteCountBits | (minuteCountMask - 1))
	w.Record(at)
	w.Record(at)
	require.Equal(t, uint64(minuteCountMask), w.Count(at, at.Add(time.Minute)))
	require.Zero(t, w.Count(at.Add(time.Minute), at.Add(2*time.Minute)))
}
