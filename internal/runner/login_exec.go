package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Coriol-is/gopod/internal/runner/mountsec"
)

// ErrLoginActive refuses work in a folder whose login CLI is running. It is a
// pre-dispatch refusal: nothing was started and no process is unaccounted for.
var ErrLoginActive = errors.New("runner: authentication is active for this chat")

const (
	// loginSettle is how long the CLI may finish by itself after a code was
	// submitted: it can still be saving credentials when it reports success.
	loginSettle = 5 * time.Second
	// loginStopTimeout bounds stopping the CLI, and again stopping its runtime
	// when the CLI's exit cannot be proven, including Docker round trips.
	loginStopTimeout = 20 * time.Second
)

// LoginExec is a native login CLI owned by the runner. Closing the attachment
// of a docker exec does not end its process, so Close also stops the process
// group; until then the folder admits no other work (ErrLoginActive).
type LoginExec struct {
	*InteractiveExec
	r           *Runner
	folder      string
	containerID string
	pidFile     string
	submitted   atomic.Bool
	done        func()
	closeOnce   sync.Once
	closeErr    error
}

// WriteStdin sends the authorization code to the CLI.
func (l *LoginExec) WriteStdin(data []byte) (int, error) {
	l.submitted.Store(true)
	return l.InteractiveExec.WriteStdin(data)
}

// Close detaches, stops the CLI and reopens the folder. Concurrent callers wait
// for the same stop. A login that cannot be proven gone takes its runtime down;
// if that fails too, Close returns an error and the folder stays held.
func (l *LoginExec) Close() error {
	l.closeOnce.Do(func() {
		_ = l.InteractiveExec.Close()
		if err := l.stop(); err != nil {
			l.closeErr = l.stopRuntime(err)
		}
		if l.closeErr != nil {
			// Hold the folder before the login stops accounting for it, until
			// the runtime is gone or provably idle.
			l.r.markExecutionUnknown(l.folder, "unresolved")
		}
		l.r.agentSlotsMu.Lock()
		delete(l.r.logins, l.folder)
		l.r.agentSlotsMu.Unlock()
		l.done()
		if l.closeErr != nil {
			l.r.log.Error("login exit unproven", slog.String("chat", l.folder), slog.Any("err", l.closeErr))
		}
	})
	return l.closeErr
}

func (l *LoginExec) stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), loginStopTimeout)
	defer cancel()
	if l.submitted.Load() && l.waitExit(ctx, loginSettle) == nil {
		l.r.removePidFile(ctx, l.containerID, l.pidFile)
		return nil
	}
	if _, err := l.r.d.Exec(ctx, l.containerID, killAgentCmd(l.pidFile, agentKillGrace), nil); err != nil && !l.r.d.containerDead(ctx, l.containerID) {
		return fmt.Errorf("runner: stopping login: %w", err)
	}
	return l.waitExit(ctx, 2*time.Second)
}

// stopRuntime ends a login that outlived its group signal, such as a detached
// child. The folder admits nothing else, so no other work is interrupted.
func (l *LoginExec) stopRuntime(cause error) error {
	l.r.log.Warn("login still running, stopping its runtime", slog.String("chat", l.folder), slog.Any("err", cause))
	ctx, cancel := context.WithTimeout(context.Background(), loginStopTimeout)
	defer cancel()
	stopErr := l.r.d.Stop(ctx, l.containerID, DefaultStopGrace)
	if l.r.d.containerDead(ctx, l.containerID) {
		return nil
	}
	return fmt.Errorf("%w: login process: %w", ErrExecutionUnproven, errors.Join(cause, stopErr))
}

// waitExit polls until only the runtime's own process is left. The folder
// admits nothing else meanwhile, so any other process belongs to the login.
func (l *LoginExec) waitExit(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if idle, err := l.r.d.quiescent(ctx, l.containerID); (err == nil && idle) || l.r.d.containerDead(ctx, l.containerID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: login process", ErrExecutionUnproven)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// StartConversationLogin selects the conversation's provider, ensures its
// runtime and starts the provider's login CLI there, all under one admission.
// Cancelling ctx closes the login; the caller must Close it in any case.
func (r *Runner) StartConversationLogin(ctx context.Context, folder string, thread int, tier Tier, al *mountsec.Allowlist) (*LoginExec, AgentProvider, error) {
	release, ok := r.tryIdleSlot(folder)
	if !ok {
		return nil, nil, ErrFolderBusy
	}
	defer release()
	sctx, err := r.selectConversation(context.WithValue(ctx, selectionLoginKey{}, true), folder, thread)
	if err != nil {
		return nil, nil, err
	}
	if err = r.verifyQuiescent(sctx, folder); err != nil {
		return nil, nil, err
	}
	id, err := r.ensure(sctx, folder, tier, al)
	if err != nil {
		return nil, nil, err
	}
	prov := r.providerForContext(sctx, folder)
	login, err := r.startLoginExec(ctx, folder, id, prov.LoginCmd())
	return login, prov, err
}

// startLoginExec runs cmd as folder's login. A drain waits for the login like
// for any other operation, and a forced one cancels it.
func (r *Runner) startLoginExec(ctx context.Context, folder, containerID string, cmd []string) (*LoginExec, error) {
	pidFile, err := newAgentPidFile()
	if err != nil {
		return nil, err
	}
	opCtx, done := r.operationContext(ctx)
	exec, err := r.d.ExecInteractive(opCtx, containerID, wrapWithPidFile(pidFile, cmd), nil)
	if err != nil {
		done()
		return nil, err
	}
	login := &LoginExec{InteractiveExec: exec, r: r, folder: folder, containerID: containerID, pidFile: pidFile, done: done}
	r.agentSlotsMu.Lock()
	if r.logins == nil {
		r.logins = make(map[string]*LoginExec)
	}
	r.logins[folder] = login
	r.agentSlotsMu.Unlock()
	context.AfterFunc(opCtx, func() { _ = login.Close() })
	return login, nil
}
