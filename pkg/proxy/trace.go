package proxy

import (
	"context"

	"github.com/ziuus/goroute/pkg/trace"
)

// traceFrom returns the request's trace id (shared with the router).
func traceFrom(ctx context.Context) string { return trace.FromContext(ctx) }
