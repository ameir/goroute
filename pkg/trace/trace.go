package trace

import (
	"context"
	"net/http"
	"sync/atomic"
)

// Alphabet is 0-9, a-z, A-Z (base62).
const Alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

var counter uint64

// NextID returns an 8-char base62 id from a monotonic counter.
func NextID() string {
	n := atomic.AddUint64(&counter, 1) - 1
	buf := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		buf[i] = Alphabet[n%62]
		n /= 62
	}
	return string(buf)
}

type key struct{}

// WithID stores id in ctx.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, key{}, id)
}

// FromContext returns the trace id, or "".
func FromContext(ctx context.Context) string {
	if v, ok := ctx.Value(key{}).(string); ok {
		return v
	}
	return ""
}

// Middleware assigns a trace id per request and sets the X-Trace-Id header.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := NextID()
		w.Header().Set("X-Trace-Id", id)
		next.ServeHTTP(w, r.WithContext(WithID(r.Context(), id)))
	})
}