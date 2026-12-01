package hooks

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tus/tusd/v2/pkg/handler"
)

type contextKey struct{}

func TestInvocationContext(t *testing.T) {
	a := assert.New(t)

	reqCtx, cancelReq := context.WithCancel(context.WithValue(context.Background(), contextKey{}, "value"))
	req := HookRequest{Event: handler.HookEvent{Context: reqCtx}}

	ctx, cancel := InvocationContext(req, 0)
	defer cancel()

	// Values from the request context are retained.
	a.Equal("value", ctx.Value(contextKey{}))

	// Cancelling the request context does not cancel the invocation.
	cancelReq()
	a.NoError(ctx.Err())

	// The returned cancel function cancels the invocation.
	cancel()
	a.ErrorIs(ctx.Err(), context.Canceled)
}

func TestInvocationContextTimeout(t *testing.T) {
	a := assert.New(t)

	ctx, cancel := InvocationContext(HookRequest{}, 50*time.Millisecond)
	defer cancel()

	_, hasDeadline := ctx.Deadline()
	a.True(hasDeadline)

	<-ctx.Done()
	a.ErrorIs(ctx.Err(), context.DeadlineExceeded)
}

func TestInvocationContextNoTimeout(t *testing.T) {
	ctx, cancel := InvocationContext(HookRequest{}, 0)
	defer cancel()

	_, hasDeadline := ctx.Deadline()
	assert.False(t, hasDeadline)
}
