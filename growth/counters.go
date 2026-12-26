package growth

import "sync/atomic"

// Process-local drop counters since start, reported by GET /funnels.
var dropQueueFull, dropRateLimited, dropBot, dropInvalid, dropWriteFailed atomic.Int64

func droppedCounts() map[string]int64 {
	return map[string]int64{
		"queue_full":   dropQueueFull.Load(),
		"rate_limited": dropRateLimited.Load(),
		"bot":          dropBot.Load(),
		"invalid":      dropInvalid.Load(),
		"write_failed": dropWriteFailed.Load(),
	}
}

func resetCounters() {
	dropQueueFull.Store(0)
	dropRateLimited.Store(0)
	dropBot.Store(0)
	dropInvalid.Store(0)
	dropWriteFailed.Store(0)
}
