package telegram

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Coriol-is/gopod/internal/runner"
)

func TestLoginFailureLogsKnownClassWithoutRawText(t *testing.T) {
	b, _, _ := diagnosticFixture(t)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: synthetic-secret", runner.ErrExecutionUnproven), "execution_unproven"},
		{fmt.Errorf("%w: synthetic-secret", runner.ErrFolderBusy), "folder_busy"},
		{errors.New("synthetic-secret"), "login_failed"},
	} {
		var logs bytes.Buffer
		b.log = slog.New(slog.NewTextHandler(&logs, nil))
		b.loginFailed(t.Context(), streamChat, 0, "owner", "start", tc.err)
		if out := logs.String(); !strings.Contains(out, "error_class="+tc.want) || strings.Contains(out, "synthetic-secret") {
			t.Errorf("want class %q without raw text, got %q", tc.want, out)
		}
	}
}
