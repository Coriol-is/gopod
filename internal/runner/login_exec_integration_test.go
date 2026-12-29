//go:build docker_integration

package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

// stubbornLogin behaves like `claude auth login`: it prints a prompt and keeps
// running after its attachment closes, with a child process of its own.
var stubbornLogin = []string{"sh", "-c", "trap '' HUP; echo ready; sleep 300 & while :; do sleep 1; done"}

func startTestLogin(t *testing.T, folder string, cmd []string) (*Runner, *LoginExec, string) {
	t.Helper()
	d := mkDocker(t)
	id := startShContainer(t, d, ContainerName(folder))
	r := integrationStreamRunner(d)
	login, err := r.startLoginExec(t.Context(), folder, id, cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = login.Close() })
	if line, err := login.ReadLine(); err != nil || !strings.Contains(line, "ready") {
		t.Fatalf("login did not start: %q %v", line, err)
	}
	return r, login, id
}

// Regression: the login CLI outlives its attachment, so the check that follows
// saw a second process and blocked the chat until a restart.
func TestIntegrationLifecycleLoginCloseLeavesChatUsable(t *testing.T) {
	folder := "inttest-login-close"
	r, login, id := startTestLogin(t, folder, stubbornLogin)
	if err := login.Close(); err != nil {
		t.Fatal(err)
	}
	release, err := r.acquireAgentSlot(t.Context(), folder)
	if err != nil {
		t.Fatalf("chat blocked after login: %v", err)
	}
	release()
	if procs, pids := containerState(t, r.d, id); strings.Contains(procs, "sleep 300") || strings.Contains(pids, "gopod-agent-") {
		t.Fatalf("login left behind: %q %q", procs, pids)
	}
}

// A message or scheduled task that arrives while the user is signing in is
// refused, but must not turn the known login into an unproven execution.
func TestIntegrationLifecycleLoginRefusesTurnsWithoutBlockingChat(t *testing.T) {
	folder := "inttest-login-turn"
	r, login, id := startTestLogin(t, folder, stubbornLogin)
	if _, err := r.acquireAgentSlot(t.Context(), folder); !errors.Is(err, ErrLoginActive) {
		t.Fatalf("turn during login: %v", err)
	}
	r.activityMu.Lock()
	r.activity[folder] = time.Now().Add(-time.Hour)
	r.activityMu.Unlock()
	r.idleWatcherSweep(t.Context(), time.Now(), time.Nanosecond)
	if r.d.containerDead(t.Context(), id) {
		t.Fatal("idle sweep killed the runtime during login")
	}
	if r.ExecutionUncertain(t.Context(), folder) {
		t.Fatal("known login marked as unproven execution")
	}
	if err := login.Close(); err != nil {
		t.Fatal(err)
	}
	release, err := r.acquireAgentSlot(t.Context(), folder)
	if err != nil {
		t.Fatalf("chat blocked after login: %v", err)
	}
	release()
}

// The CLI may still be saving credentials when it reports success, so after a
// submitted code it gets time to exit by itself before it is signalled.
func TestIntegrationLifecycleLoginFinishesBeforeStop(t *testing.T) {
	folder := "inttest-login-settle"
	r, login, id := startTestLogin(t, folder, []string{"sh", "-c", "trap '' HUP; echo ready; read code; sleep 1; echo saved > /tmp/credentials"})
	if _, err := login.WriteStdin([]byte("code\n")); err != nil {
		t.Fatal(err)
	}
	if err := login.Close(); err != nil {
		t.Fatal(err)
	}
	if _, files := containerState(t, r.d, id); !strings.Contains(files, "credentials") {
		t.Fatalf("login stopped before saving credentials: %q", files)
	}
}

func TestIntegrationLifecycleLoginDrain(t *testing.T) {
	r, _, _ := startTestLogin(t, "inttest-login-drain", stubbornLogin)
	r.BeginDrain()
	wait, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := r.WaitDrained(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("graceful drain ignored login: %v", err)
	}
	force, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	if err := r.ForceDrain(force); err != nil {
		t.Fatalf("force drain: %v", err)
	}
}

// A child that left the login's process group survives the group signal, so
// only stopping the runtime proves that the login is over.
func TestIntegrationLifecycleLoginDetachedChildLeavesChatUsable(t *testing.T) {
	folder := "inttest-login-detached"
	r, login, id := startTestLogin(t, folder, []string{"sh", "-c", "setsid sleep 300 >/dev/null 2>&1 & echo ready; sleep 300"})
	if err := login.Close(); err != nil {
		t.Fatalf("detached child left unproven: %v", err)
	}
	if !r.d.containerDead(t.Context(), id) {
		t.Fatal("runtime with a detached login child is still running")
	}
	release, err := r.acquireAgentSlot(t.Context(), folder)
	if err != nil {
		t.Fatalf("chat blocked after login: %v", err)
	}
	release()
}

// When even the runtime's death cannot be established, a drain must not report
// success while the login may still be alive. The hold ends with the login.
func TestIntegrationLifecycleUnprovenLoginBlocksDrain(t *testing.T) {
	folder := "inttest-login-unproven"
	r, login, id := startTestLogin(t, folder, stubbornLogin)
	docker := r.d
	broken, err := client.NewClientWithOpts(client.WithHost("tcp://127.0.0.1:1"), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer broken.Close()
	r.d = &Docker{cli: broken, log: quietLog()}
	err = login.Close()
	r.d = docker
	if !errors.Is(err, ErrExecutionUnproven) {
		t.Fatalf("close without Docker: %v", err)
	}
	if err := r.WaitDrained(t.Context()); !errors.Is(err, ErrExecutionUnproven) {
		t.Fatalf("drain ignored a live login: %v", err)
	}
	if _, err := r.d.Exec(t.Context(), id, killAgentCmd(login.pidFile, agentKillGrace), nil); err != nil {
		t.Fatal(err)
	}
	if err := login.waitExit(t.Context(), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	release, err := r.acquireAgentSlot(t.Context(), folder)
	if err != nil {
		t.Fatalf("idle chat blocked after a Docker outage: %v", err)
	}
	release()
}
