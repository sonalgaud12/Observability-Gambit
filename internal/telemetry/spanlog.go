package telemetry

import (
	"context"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// SpanLog keeps the spans of in-flight traces in memory, so the live game can
// put a move's real span waterfall in its own event stream without querying
// the trace backend. It is a span processor: Setup installs the shared Spans
// instance next to the OTLP exporter, and it only observes (it never changes
// or drops a span).
//
// Memory is bounded three ways: a trace is dropped as soon as its root span
// ends, at most maxTraces traces are held (the oldest goes first, for a root
// that never ends), and at most maxHeldSpans spans are kept per trace.
type SpanLog struct {
	mu     sync.Mutex
	traces map[trace.TraceID]*heldTrace
	order  []trace.TraceID // insertion order, for eviction
	seq    int
}

const (
	maxTraces    = 64
	maxHeldSpans = 256
)

// Spans is the process-wide log that Setup installs.
var Spans = NewSpanLog()

// NewSpanLog returns an empty log. Tests that build their own TracerProvider
// can register one with sdktrace.WithSpanProcessor.
func NewSpanLog() *SpanLog { return &SpanLog{traces: map[trace.TraceID]*heldTrace{}} }

type heldTrace struct {
	spans map[trace.SpanID]*heldSpan
}

type heldSpan struct {
	seq    int
	id     trace.SpanID
	parent trace.SpanID
	name   string
	start  time.Time
	end    time.Time // zero while the span is open
	failed bool
	attrs  []attribute.KeyValue
}

// SpanRecord is one span of a move's trace, as the live game reports it.
//
// Parent is the index (in the same array) of the parent span, or -1 for the
// root and for a span whose parent is not in the array. StartMS is the offset
// from the earliest span's start; DurMS the span's duration. Open is true for
// a span that had not ended when the array was taken (the move's root span
// stays open until the move is graded); its DurMS is then the time elapsed so
// far, not a final duration.
type SpanRecord struct {
	Name    string         `json:"name"`
	Parent  int            `json:"parent"`
	StartMS float64        `json:"start_ms"`
	DurMS   float64        `json:"dur_ms"`
	Error   bool           `json:"error,omitempty"`
	Open    bool           `json:"open,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
}

// shownAttrs are the attributes a SpanRecord carries, for display only.
var shownAttrs = map[attribute.Key]bool{
	"gen_ai.operation.name":          true,
	"gen_ai.request.model":           true,
	"gen_ai.response.model":          true,
	"gen_ai.tool.name":               true,
	"gen_ai.usage.input_tokens":      true,
	"gen_ai.usage.output_tokens":     true,
	"gen_ai.response.finish_reasons": true,
	"error.type":                     true,
	"chess.move.uci":                 true,
}

const maxAttrChars = 64

func (l *SpanLog) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	sc := s.SpanContext()
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.traces[sc.TraceID()]
	if t == nil {
		if len(l.order) >= maxTraces {
			delete(l.traces, l.order[0])
			l.order = l.order[1:]
		}
		t = &heldTrace{spans: map[trace.SpanID]*heldSpan{}}
		l.traces[sc.TraceID()] = t
		l.order = append(l.order, sc.TraceID())
	}
	if len(t.spans) >= maxHeldSpans {
		return
	}
	l.seq++
	t.spans[sc.SpanID()] = &heldSpan{
		seq: l.seq, id: sc.SpanID(), parent: s.Parent().SpanID(), name: s.Name(), start: s.StartTime(),
	}
}

func (l *SpanLog) OnEnd(s sdktrace.ReadOnlySpan) {
	sc := s.SpanContext()
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.traces[sc.TraceID()]
	if t == nil {
		return
	}
	if hs := t.spans[sc.SpanID()]; hs != nil {
		hs.name, hs.start, hs.end = s.Name(), s.StartTime(), s.EndTime()
		hs.failed = s.Status().Code == codes.Error
		for _, kv := range s.Attributes() {
			if shownAttrs[kv.Key] {
				hs.attrs = append(hs.attrs, kv)
			}
		}
	}
	// The root ending closes the trace: nothing reads it afterwards.
	if !s.Parent().IsValid() {
		l.dropLocked(sc.TraceID())
	}
}

func (l *SpanLog) dropLocked(id trace.TraceID) {
	delete(l.traces, id)
	for i, o := range l.order {
		if o == id {
			l.order = append(l.order[:i], l.order[i+1:]...)
			break
		}
	}
}

func (l *SpanLog) Shutdown(context.Context) error   { return nil }
func (l *SpanLog) ForceFlush(context.Context) error { return nil }

// Snapshot returns the spans held for a trace, at most limit of them, parents
// before children (ordered by start), or nil if there are none (the trace is
// unknown, or no span processor was installed, as with OTEL_SDK_DISABLED).
// Only spans the SDK actually created are reported; nothing is synthesised.
func (l *SpanLog) Snapshot(traceID string, limit int) []SpanRecord {
	id, err := trace.TraceIDFromHex(traceID)
	if err != nil {
		return nil
	}
	l.mu.Lock()
	t := l.traces[id]
	var held []heldSpan
	if t != nil {
		for _, hs := range t.spans {
			held = append(held, *hs)
		}
	}
	l.mu.Unlock()
	if len(held) == 0 {
		return nil
	}
	// seq follows creation order, and a parent is always created before its children.
	sort.Slice(held, func(i, j int) bool { return held[i].seq < held[j].seq })
	if limit > 0 && len(held) > limit {
		held = held[:limit]
	}
	origin, now := held[0].start, time.Now()
	for _, h := range held {
		if h.start.Before(origin) {
			origin = h.start
		}
	}
	index := make(map[trace.SpanID]int, len(held))
	for i, h := range held {
		index[h.id] = i
	}
	out := make([]SpanRecord, len(held))
	for i, h := range held {
		parent := -1
		if p, ok := index[h.parent]; ok {
			parent = p
		}
		end, open := h.end, h.end.IsZero()
		if open {
			end = now
		}
		r := SpanRecord{
			Name: h.name, Parent: parent, Error: h.failed, Open: open,
			StartMS: ms(h.start.Sub(origin)), DurMS: ms(end.Sub(h.start)),
		}
		if len(h.attrs) > 0 {
			r.Attrs = make(map[string]any, len(h.attrs))
			for _, kv := range h.attrs {
				r.Attrs[string(kv.Key)] = attrValue(kv)
			}
		}
		out[i] = r
	}
	return out
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func attrValue(kv attribute.KeyValue) any {
	switch kv.Value.Type() {
	case attribute.INT64:
		return kv.Value.AsInt64()
	case attribute.FLOAT64:
		return kv.Value.AsFloat64()
	case attribute.BOOL:
		return kv.Value.AsBool()
	}
	s := kv.Value.Emit()
	if r := []rune(s); len(r) > maxAttrChars {
		s = string(r[:maxAttrChars]) + "…"
	}
	return s
}
