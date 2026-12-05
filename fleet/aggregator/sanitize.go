package aggregator

// Everything the aggregator stores or serves came from another process. The
// tracer in this repository keeps its spans small (MaxTagsPerSpan, MaxTagValueBytes,
// MaxCapturedPayloadBytes), but the aggregator is a network service: a different
// client library, a misconfigured service or an unauthenticated caller can send
// anything the JSON can carry, and every transport converges on AcceptSpans and
// AcceptHeartbeat. This file is the one place those inputs are bounded.
//
// Clamping rather than rejecting, deliberately. A span with a 10 KB route is still
// a real request, and refusing the batch would hand its sender a permanent error
// for something it cannot fix. What must not happen is the store holding it at
// full size, or a number that overflows the arithmetic done on it later — a
// duration of 1e308 ms makes the topology's running sum +Inf, and json.Marshal
// then refuses to encode the topology for every viewer until the node is swept.
//
// Structurally invalid spans (bad ids) are still rejected: Span.Valid decides that,
// and a batch containing one is refused whole, as before.

import (
	"errors"
	"math"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2/dashboard"
	"github.com/nelthaarion/breeze/v2/fleet"
)

// ErrBatchTooLarge is returned for a batch with more than maxSpansPerBatch spans.
// The HTTP ingest answers it with 413, which the Tracer reads as "send fewer".
var ErrBatchTooLarge = errors.New("span batch too large")

const (
	// maxSpansPerBatch bounds one batch. The tracer sends 200 by default; this is
	// headroom for other senders, not a target. Without it a single 32 MiB request
	// could decode to a couple of hundred thousand spans in one call.
	maxSpansPerBatch = 10000

	maxServiceNameLen = 128
	maxRouteLen       = 256
	maxMethodLen      = 16
	maxErrorLen       = 1024

	// Tags: the tracer allows 32 keys of 64+128 bytes. These are looser, so a
	// sender with a somewhat different limit is not clipped, but still bounded.
	maxTagsIngested = 64
	maxTagKeyLen    = 64
	maxTagValueLen  = 256

	maxTimelineSteps = 512
	maxTimelineDepth = 16
	maxStepTextLen   = 256
	maxStepMetaKeys  = 16
	maxStepMetaText  = 512

	// maxPayloadBytes matches fleet.MaxCapturedPayloadBytes.
	maxPayloadBytes = fleet.MaxCapturedPayloadBytes

	// maxDurationMs is a week. A single request longer than that is not a request,
	// and the cap keeps float-to-int conversions and running sums far from overflow.
	maxDurationMs = 7 * 24 * 3600 * 1000.0

	// maxStartNano is the year 2100: anything later is a unit mistake, and
	// start + duration must not overflow int64.
	maxStartNano = int64(4102444800) * int64(time.Second)

	maxStatus = 999
)

// clampString shortens s to at most max bytes without splitting a rune.
func clampString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for i := 0; i < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); i++ {
		cut--
	}
	return s[:cut]
}

// sanitizeSpan returns sp with every field bounded. The input is not modified:
// callers may hold the slice they decoded, and the tag map is shared with it.
func sanitizeSpan(sp fleet.Span, now time.Time) fleet.Span {
	sp.Service = clampString(sp.Service, maxServiceNameLen)
	sp.Route = clampString(sp.Route, maxRouteLen)
	sp.Method = clampString(sp.Method, maxMethodLen)
	sp.Error = clampString(sp.Error, maxErrorLen)

	if sp.Status < 0 {
		sp.Status = 0
	} else if sp.Status > maxStatus {
		sp.Status = maxStatus
	}

	// NaN fails both comparisons below, so test it explicitly.
	if math.IsNaN(sp.DurationMs) || sp.DurationMs < 0 {
		sp.DurationMs = 0
	} else if sp.DurationMs > maxDurationMs {
		sp.DurationMs = maxDurationMs
	}

	if sp.StartNanoUTC <= 0 || sp.StartNanoUTC > maxStartNano {
		sp.StartNanoUTC = now.UnixNano()
	}

	sp.Tags = sanitizeTags(sp.Tags)
	sp.Timeline = sanitizeTimeline(sp.Timeline)

	if len(sp.RequestPayload) > maxPayloadBytes {
		sp.RequestPayload = nil
	}
	if len(sp.ResponsePayload) > maxPayloadBytes {
		sp.ResponsePayload = nil
	}
	return sp
}

// sanitizeTags returns tags unchanged when they are within bounds, which is
// every span from this repository's tracer, and a clamped copy otherwise.
func sanitizeTags(tags map[string]string) map[string]string {
	if len(tags) == 0 {
		return tags
	}
	within := len(tags) <= maxTagsIngested
	if within {
		for k, v := range tags {
			if len(k) > maxTagKeyLen || len(v) > maxTagValueLen {
				within = false
				break
			}
		}
	}
	if within {
		return tags
	}
	// Sorted so which tags survive is deterministic rather than a property of map
	// iteration order: the same oversized span keeps the same tags on every retry.
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, min(len(keys), maxTagsIngested))
	for _, k := range keys {
		if len(out) >= maxTagsIngested {
			break
		}
		if k == "" {
			continue
		}
		out[clampString(k, maxTagKeyLen)] = clampString(tags[k], maxTagValueLen)
	}
	return out
}

// sanitizeTimeline bounds the step tree. Like tags it returns its input when
// that is already within bounds, so the check is the only cost for ordinary spans.
func sanitizeTimeline(steps []dashboard.TimelineStep) []dashboard.TimelineStep {
	if len(steps) == 0 {
		return steps
	}
	count := 0
	if timelineWithinLimits(steps, 1, &count) {
		return steps
	}
	count = 0
	return clampTimeline(steps, 1, &count)
}

func timelineWithinLimits(steps []dashboard.TimelineStep, depth int, count *int) bool {
	if depth > maxTimelineDepth {
		return false
	}
	for i := range steps {
		*count++
		if *count > maxTimelineSteps {
			return false
		}
		st := &steps[i]
		if len(st.ID) > maxStepTextLen || len(st.Name) > maxStepTextLen ||
			st.Duration < 0 || st.Duration > maxStepDurationUs {
			return false
		}
		if !metadataWithinLimits(st.Metadata) {
			return false
		}
		if len(st.Children) > 0 && !timelineWithinLimits(st.Children, depth+1, count) {
			return false
		}
	}
	return true
}

// maxStepDurationUs is maxDurationMs in the timeline's unit.
const maxStepDurationUs = int64(maxDurationMs) * 1000

func clampTimeline(steps []dashboard.TimelineStep, depth int, count *int) []dashboard.TimelineStep {
	if depth > maxTimelineDepth {
		return nil
	}
	out := make([]dashboard.TimelineStep, 0, len(steps))
	for i := range steps {
		if *count >= maxTimelineSteps {
			break
		}
		*count++
		st := steps[i]
		st.ID = clampString(st.ID, maxStepTextLen)
		st.Name = clampString(st.Name, maxStepTextLen)
		if st.Duration < 0 {
			st.Duration = 0
		} else if st.Duration > maxStepDurationUs {
			st.Duration = maxStepDurationUs
		}
		st.Metadata = clampMetadata(st.Metadata)
		if len(st.Children) > 0 {
			st.Children = clampTimeline(st.Children, depth+1, count)
		}
		out = append(out, st)
	}
	return out
}

func metadataWithinLimits(m map[string]any) bool {
	if len(m) > maxStepMetaKeys {
		return false
	}
	for k, v := range m {
		if len(k) > maxTagKeyLen || !scalarWithinLimits(v) {
			return false
		}
	}
	return true
}

func scalarWithinLimits(v any) bool {
	switch x := v.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	case string:
		return len(x) <= maxStepMetaText
	default:
		// Maps and slices: unbounded depth and size, and nothing in the Fleet
		// view renders them.
		return false
	}
}

func clampMetadata(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, min(len(keys), maxStepMetaKeys))
	for _, k := range keys {
		if len(out) >= maxStepMetaKeys {
			break
		}
		v := m[k]
		if s, ok := v.(string); ok {
			v = clampString(s, maxStepMetaText)
		} else if !scalarWithinLimits(v) {
			continue
		}
		out[clampString(k, maxTagKeyLen)] = v
	}
	return out
}

// Heartbeat bounds. A service name here becomes a node on the topology graph and
// a key in the registry, so these also bound how much an unauthenticated sender
// can make the aggregator remember.
const (
	maxInstanceIDLen = 128
	maxVersionLen    = 64
	maxHashLen       = 128
	maxURLLen        = 2048
	maxRPS           = 1e9
)

// sanitizeHeartbeat bounds a heartbeat's fields.
func sanitizeHeartbeat(hb fleet.Heartbeat) fleet.Heartbeat {
	hb.Service = clampString(hb.Service, maxServiceNameLen)
	hb.InstanceID = clampString(hb.InstanceID, maxInstanceIDLen)
	hb.Version = clampString(hb.Version, maxVersionLen)
	hb.OpenAPIHash = clampString(hb.OpenAPIHash, maxHashLen)
	// A URL cut in the middle is not a URL: dropping it is the honest answer, and
	// the service simply has no log stitching or schema until it sends a sane one.
	if len(hb.OpenAPIURL) > maxURLLen {
		hb.OpenAPIURL = ""
	}
	if len(hb.DashboardURL) > maxURLLen {
		hb.DashboardURL = ""
	}
	if math.IsNaN(hb.RPS) || hb.RPS < 0 {
		hb.RPS = 0
	} else if hb.RPS > maxRPS {
		hb.RPS = maxRPS
	}
	if math.IsNaN(hb.ErrorRate) || hb.ErrorRate < 0 {
		hb.ErrorRate = 0
	} else if hb.ErrorRate > 1 {
		hb.ErrorRate = 1
	}
	return hb
}
