package metrics

import (
	"sync/atomic"
	"time"
)

// Each bucket packs its minute number and event count into one word so that
// rotation and increments are a single compare-and-swap: a writer can never
// clear an event that another writer already recorded for the new minute.
const (
	minuteCountBits = 28
	minuteCountMask = 1<<minuteCountBits - 1
)

// MinuteCounts retains the 60-minute evaluation window, the current minute,
// and one extra minute so that an evaluation crossing a minute boundary can
// still use its original window. Events are local to the recording instance.
// A bucket saturates at 2^28-1 events per minute.
type MinuteCounts struct {
	buckets [62]atomic.Uint64
}

func (w *MinuteCounts) Record(at time.Time) {
	minute := at.Unix() / 60
	if minute < 0 {
		return
	}
	b := &w.buckets[uint64(minute)%uint64(len(w.buckets))]
	for {
		old := b.Load()
		current, count := int64(old>>minuteCountBits), old&minuteCountMask
		next := uint64(minute)<<minuteCountBits | 1
		switch {
		case current > minute:
			return // The bucket already belongs to a later minute.
		case current == minute:
			if count == minuteCountMask {
				return
			}
			next = old + 1
		}
		if b.CompareAndSwap(old, next) {
			return
		}
	}
}

func (w *MinuteCounts) Count(start, end time.Time) uint64 {
	var n uint64
	for i := range w.buckets {
		v := w.buckets[i].Load()
		minute := int64(v >> minuteCountBits)
		if minute*60 >= start.Unix() && minute*60 < end.Unix() {
			n += v & minuteCountMask
		}
	}
	return n
}
