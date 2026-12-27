package taskexec

import (
	"errors"
	"testing"

	"github.com/Coriol-is/gopod/internal/queue"
	"github.com/Coriol-is/gopod/internal/runner"
)

// A task due while the user is signing in must be retried, not failed.
func TestLoginInProgressLeavesTaskRetryable(t *testing.T) {
	if err := mapPreSpawn(runner.ErrLoginActive); !errors.Is(err, queue.ErrNotStarted) {
		t.Fatalf("got %v, want ErrNotStarted", err)
	}
}
