//go:build linux || darwin

package preview3

import "context"

func (p *HTTP) startCallContext(ctx context.Context) (context.Context, context.CancelFunc, func() bool) {
	// These roots carry no caller values or deadline. Using the HTTP owner as
	// parent propagates shutdown without a separate cancellation callback.
	if ctx == context.Background() || ctx == context.TODO() {
		callCtx, cancel := context.WithTimeout(p.ctx, p.config.Timeout)
		return callCtx, cancel, noopStop
	}
	callCtx, cancel := context.WithTimeout(ctx, p.config.Timeout)
	return callCtx, cancel, context.AfterFunc(p.ctx, cancel)
}

func noopStop() bool { return true }
