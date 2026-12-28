package otel

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/propagation"

	"github.com/AlexGalhardo/vukem/queue"
)

// TracePropagator carries the trace context of a dispatch to its job, so the
// job continues the trace of the request that dispatched it. The provider
// registers it; a queue built by hand takes it with Queue.Propagate.
//
// It stores the W3C traceparent and tracestate with the job, never baggage.
// It is Optional: a jobs table without the meta column keeps working, and
// its jobs start a new trace.
func TracePropagator() queue.Propagator {
	w3c := propagation.TraceContext{}

	return queue.Propagator{
		Key: "traceparent",
		Extract: func(ctx context.Context) (string, bool) {
			carrier := propagation.MapCarrier{}
			w3c.Inject(ctx, carrier)

			parent := carrier.Get("traceparent")
			if parent == "" {
				return "", false
			}

			if state := carrier.Get("tracestate"); state != "" {
				// A traceparent has no line break, so it separates the two.
				parent += "\n" + state
			}

			return parent, true
		},
		Inject: func(ctx context.Context, value string) context.Context {
			parent, state, _ := strings.Cut(value, "\n")

			return w3c.Extract(ctx, propagation.MapCarrier{"traceparent": parent, "tracestate": state})
		},
		Optional: true,
	}
}
