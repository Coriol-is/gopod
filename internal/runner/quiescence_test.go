package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

// quiescenceRunner has one running owner container. top answers each process
// listing with the number of live processes, or an error for a failed listing.
func quiescenceRunner(t *testing.T, top func(context.Context) (int, error)) *Runner {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(req.URL.Path, "/v1.47") {
		case "/containers/json":
			fmt.Fprintf(w, `[{"Id":"owner-id","Names":["/%s"]}]`, ContainerName("owner"))
		case "/containers/owner-id/json":
			fmt.Fprint(w, `{"Id":"owner-id","State":{"Running":true}}`)
		case "/containers/owner-id/top":
			n, err := top(req.Context())
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"message":%q}`, err)
				return
			}
			rows := strings.TrimSuffix(strings.Repeat(`["1"],`, n), ",")
			fmt.Fprintf(w, `{"Titles":["PID"],"Processes":[%s]}`, rows)
		default:
			t.Errorf("unexpected request %v", req.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.47"), client.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	r := silentRunner()
	r.d = &Docker{cli: cli, log: quietLog()}
	return r
}

// A user turn cancels background work, possibly while that work is still
// checking an idle container. The aborted check is not evidence of a process.
func TestCancelledQuiescenceCheckDoesNotBlockChat(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := quiescenceRunner(t, func(req context.Context) (int, error) {
		cancel()
		select { // let a caller bound to the cancelled context give up first
		case <-req.Done():
		case <-time.After(200 * time.Millisecond):
		}
		return 1, nil
	})
	if release, err := r.acquireBackgroundSlot(ctx, "owner", cancel); err == nil {
		release()
	} else if errors.Is(err, ErrExecutionUnproven) {
		t.Errorf("cancellation reported as an unproven exit: %v", err)
	}
	release, err := r.acquireAgentSlot(t.Context(), "owner")
	if err != nil {
		t.Fatalf("idle chat blocked: %v", err)
	}
	release()
}

func TestFailedQuiescenceCheckHoldsChatUntilProvenIdle(t *testing.T) {
	processes, failure := 1, errors.New("daemon busy")
	r := quiescenceRunner(t, func(context.Context) (int, error) { return processes, failure })
	refused := func(state string) {
		t.Helper()
		if release, err := r.acquireAgentSlot(t.Context(), "owner"); !errors.Is(err, ErrExecutionUnproven) {
			if err == nil {
				release()
			}
			t.Fatalf("%s: admitted, err=%v", state, err)
		}
	}
	refused("listing fails")
	refused("listing still fails")
	processes, failure = 2, nil
	refused("another process is alive")
	processes = 1
	release, err := r.acquireAgentSlot(t.Context(), "owner")
	if err != nil {
		t.Fatalf("proven idle chat still blocked: %v", err)
	}
	release()
}

// An observed stray process keeps the stronger evidence requirement: only the
// container's death clears it, and a later failed listing must not weaken that.
func TestObservedStrayProcessHoldsChatUntilContainerExit(t *testing.T) {
	processes, failure := 2, error(nil)
	r := quiescenceRunner(t, func(context.Context) (int, error) { return processes, failure })
	check := func(state string) {
		t.Helper()
		if err := r.verifyQuiescent(t.Context(), "owner"); state != "idle" && !errors.Is(err, ErrExecutionUnproven) {
			t.Fatalf("%s: err=%v", state, err)
		}
		if !r.ExecutionUncertain(t.Context(), "owner") {
			t.Fatalf("%s: marker cleared while the container runs", state)
		}
	}
	check("stray process")
	failure = errors.New("daemon busy")
	check("listing fails")
	processes, failure = 1, nil
	check("idle")
}
