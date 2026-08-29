// Package logx carries a per-request logger through a context so every layer
// (pipeline, engines) logs under the same job ID without races between
// concurrent chats. Falls back to the process logger when none is attached.
package logx

import (
	"context"
	"log"
)

type ctxKey struct{}

// With attaches a request-scoped log function to ctx.
func With(ctx context.Context, logf func(format string, args ...any)) context.Context {
	if logf == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, logf)
}

// Logf logs via the context's request logger, or log.Printf when absent.
func Logf(ctx context.Context, format string, args ...any) {
	if v := ctx.Value(ctxKey{}); v != nil {
		if fn, ok := v.(func(format string, args ...any)); ok && fn != nil {
			fn(format, args...)
			return
		}
	}
	log.Printf(format, args...)
}
