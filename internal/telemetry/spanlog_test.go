package telemetry

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func TestSpanLogSnapshot(t *testing.T) {
	log := NewSpanLog()
	tr := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(log)).Tracer("t")

	ctx, root := tr.Start(context.Background(), "root")
	tid := root.SpanContext().TraceID().String()
	cctx, child := tr.Start(ctx, "child", withAttrs(
		attribute.String("gen_ai.request.model", "m"),
		attribute.Int("gen_ai.usage.input_tokens", 7),
		attribute.String("gen_ai.input.messages", "secret prompt"), // not on the allow-list
		attribute.String("gen_ai.tool.name", strings.Repeat("x", 200)),
	))
	_, grand := tr.Start(cctx, "grandchild")
	grand.SetStatus(codes.Error, errors.New("boom").Error())
	grand.End()
	child.End()

	got := log.Snapshot(tid, 50)
	if len(got) != 3 {
		t.Fatalf("got %d spans, want 3: %+v", len(got), got)
	}
	if got[0].Name != "root" || got[0].Parent != -1 || !got[0].Open || got[0].StartMS != 0 {
		t.Errorf("root = %+v", got[0])
	}
	if got[1].Name != "child" || got[1].Parent != 0 || got[1].Open {
		t.Errorf("child = %+v", got[1])
	}
	if got[2].Name != "grandchild" || got[2].Parent != 1 || !got[2].Error {
		t.Errorf("grandchild = %+v", got[2])
	}
	if got[1].Attrs["gen_ai.request.model"] != "m" || got[1].Attrs["gen_ai.usage.input_tokens"] != int64(7) {
		t.Errorf("attrs = %v", got[1].Attrs)
	}
	if _, leaked := got[1].Attrs["gen_ai.input.messages"]; leaked {
		t.Errorf("message content must never be copied: %v", got[1].Attrs)
	}
	if v := got[1].Attrs["gen_ai.tool.name"].(string); len([]rune(v)) > maxAttrChars+1 {
		t.Errorf("attribute not truncated: %d chars", len(v))
	}
	if cut := log.Snapshot(tid, 2); len(cut) != 2 || cut[1].Name != "child" {
		t.Errorf("limit 2 = %+v, want the first two in start order", cut)
	}

	// The root ending releases the trace.
	root.End()
	if got := log.Snapshot(tid, 50); got != nil {
		t.Errorf("trace still held after its root ended: %+v", got)
	}
	if log.Snapshot("not-a-trace-id", 50) != nil {
		t.Error("bad trace id returned spans")
	}
}

func TestSpanLogBounded(t *testing.T) {
	log := NewSpanLog()
	tr := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(log)).Tracer("t")
	for i := 0; i < maxTraces+10; i++ {
		tr.Start(context.Background(), "never ends")
	}
	if len(log.traces) > maxTraces || len(log.order) > maxTraces {
		t.Errorf("held %d traces, cap %d", len(log.traces), maxTraces)
	}
	ctx, root := tr.Start(context.Background(), "busy")
	for i := 0; i < maxHeldSpans+20; i++ {
		_, s := tr.Start(ctx, "s")
		s.End()
	}
	if n := len(log.traces[root.SpanContext().TraceID()].spans); n > maxHeldSpans {
		t.Errorf("held %d spans in one trace, cap %d", n, maxHeldSpans)
	}
}

func withAttrs(kv ...attribute.KeyValue) trace.SpanStartOption { return trace.WithAttributes(kv...) }
