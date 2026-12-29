package hooks

import (
	"context"
	"time"
)

// InvocationContext returns the context that hook backends should use for invoking
// a hook. It retains the values from the request context in req.Event.Context, for
// example for tracing, but is not cancelled when the request ends. This allows
// hooks to complete even if the client aborts the request or if the hook is invoked
// asynchronously after the response has been sent.
//
// If timeout is greater than zero, the returned context is cancelled once the timeout
// is reached. The returned cancel function must always be called.
func InvocationContext(req HookRequest, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Event.Context != nil {
		ctx = context.WithoutCancel(req.Event.Context)
	}

	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}
