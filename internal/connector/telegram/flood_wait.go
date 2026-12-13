package telegram

import (
	"context"

	"github.com/gotd/td/tgerr"
)

// Each page may retry three times; exhausting this budget aborts the sync
// without advancing its cursor. Other RPC failures are never retried here.
const maxFloodWaitRetries = 3

// retryFloodWait repeats the same request only after Telegram's full requested
// delay (plus the SDK's one-second safety margin). FloodWait's timer honors
// cancellation, including long server delays; we never shorten the delay.
func retryFloodWait[T any](ctx context.Context, call func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		result, err := call()
		if err == nil || attempt >= maxFloodWaitRetries {
			return result, err
		}
		if retry, err := tgerr.FloodWait(ctx, err); !retry {
			var zero T
			return zero, err
		}
	}
}
