package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pierrejochem/duod/internal/config"
	"github.com/pierrejochem/duod/internal/runner"
	"github.com/pierrejochem/duod/internal/state"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type hangingRunner struct{}

func (hangingRunner) Run(ctx context.Context, _ runner.Cmd) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, nil
	}
}

func TestCommandsTimeOut(t *testing.T) {
	cfg, err := config.Parse([]byte("stateDir: " + t.TempDir() + `
commandTimeout: 50ms
apps:
  - name: shop
    source: {repoURL: /nonexistent}
    slots: {blue: {port: 18081}, green: {port: 18082}}
    proxy: {configFile: /tmp/x.conf}
`))
	expect(t, err == nil, "parse: %v", err)
	ctrl, err := New(cfg, hangingRunner{}, discard())
	expect(t, err == nil, "new: %v", err)
	a, _ := ctrl.App("shop")

	start := time.Now()
	err = a.project(state.Blue, t.TempDir(), "abc").Up(context.Background())

	expect(t, err != nil && time.Since(start) < 2*time.Second, "compose up returned %v after %s", err, time.Since(start))
}

func TestAbortDuringAnalysisRollsBack(t *testing.T) {
	handler := http.HandlerFunc(ok)
	h, v1, v2 := analysisHarness(t, &handler)
	aborted := make(chan error, 1)
	var once sync.Once
	handler = func(http.ResponseWriter, *http.Request) {
		once.Do(func() { go func() { aborted <- h.app.Abort(context.Background()) }() })
	}

	_ = h.app.Promote(context.Background())

	expect(t, <-aborted == nil, "abort must be accepted during the analysis")
	st := h.app.Snapshot()
	expect(t, st.ActiveSlot == state.Blue && st.ActiveRevision == v1, "active = %s@%s", st.ActiveSlot, st.ActiveRevision)
	expect(t, st.FailedRevision == v2 && strings.Contains(st.FailureReason, "aborted by user"), "failed = %s (%s)", st.FailedRevision, st.FailureReason)
	expect(t, h.proxyRoutesTo(h.blue) && !h.fake.isRunning("shop-green"), "green must be removed after traffic is back on blue")
}

func eventually(t *testing.T, cond func() bool, what string) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// within fails when fn blocks, e.g. on the app lock.
func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s is blocked", what)
		return nil
	}
}

func TestAppStaysManagedDuringRollout(t *testing.T) {
	h := newHarness(t, nil)
	h.repo.commit("v1", good)
	h.sync()
	h.repo.commit("v2", good+"# v2\n")
	release := make(chan struct{})
	h.fake.beforeUp = func(args []string) {
		if cmd := strings.Join(args, " "); strings.Contains(cmd, "-p shop-green") && strings.Contains(cmd, " up ") {
			<-release // a slow image pull
		}
	}
	h.app.global.ReconcileInterval.Duration = 20 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() { stop(); <-stopped })
	h.app.Refresh()
	go func() { h.app.Run(ctx); close(stopped) }()
	defer close(release)
	eventually(t, func() bool { return h.app.Snapshot().Phase == state.PhaseProgressing }, "the rollout")

	err := within(t, "rollback", func() error { return h.app.Rollback(ctx) })
	expect(t, errors.Is(err, ErrConflict), "rollback = %v", err)

	h.fake.kill("shop-blue")
	eventually(t, func() bool { return h.fake.isRunning("shop-blue") }, "self-heal of the active slot")

	v3 := h.repo.commit("v3", good+"# v3\n")
	h.app.Refresh()
	eventually(t, func() bool { return h.app.Snapshot().TargetRevision == v3 }, "git fetch")
	expect(t, h.app.Snapshot().Phase == state.PhaseProgressing, "rollout must still be running")
}

func TestRollbackDuringAnalysis(t *testing.T) {
	handler := http.HandlerFunc(ok)
	h, v1, v2 := analysisHarness(t, &handler)
	h.app.ppProbe.Client.Timeout = 5 * time.Second
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	handler = func(_ http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	promoted := make(chan error, 1)
	go func() { promoted <- h.app.Promote(context.Background()) }()
	<-started

	h.tick() // the control loop keeps running and must not start a second analysis
	expect(t, h.app.Snapshot().Phase == state.PhaseProgressing, "phase = %s", h.app.Snapshot().Phase)
	err := within(t, "rollback", func() error { return h.app.Rollback(context.Background()) })
	expect(t, err == nil, "rollback = %v", err)
	close(release)
	<-promoted

	st := h.app.Snapshot()
	expect(t, st.ActiveSlot == state.Blue && st.ActiveRevision == v1, "active = %s@%s", st.ActiveSlot, st.ActiveRevision)
	expect(t, st.FailedRevision == v2 && strings.Contains(st.FailureReason, "rolled back by user"), "failed = %s (%s)", st.FailedRevision, st.FailureReason)
	expect(t, h.proxyRoutesTo(h.blue), "traffic must be back on blue")
}

func TestSelfHealRestartsHungContainers(t *testing.T) {
	h := newHarness(t, nil)
	h.repo.commit("v1", good)
	h.sync()
	// running but not answering: `up --no-recreate` leaves it alone
	hang := func() {
		h.fake.mu.Lock()
		h.fake.healthy["shop-blue"] = false
		h.fake.mu.Unlock()
	}
	heal := func() {
		h.app.st.LastSelfHeal = time.Time{} // skip the pause between attempts
		h.tick()
	}
	hang()
	h.fake.beforeUp = func(args []string) {}
	h.fake.reset()
	h.tick()
	h.tick() // failureThreshold reached: the gentle attempt first
	expect(t, !h.fake.saw(" restart"), "no restart on the first attempt: %v", h.fake.cmds)

	heal()
	expect(t, h.fake.saw("-p shop-blue") && h.fake.saw(" restart"), "hung slot must be restarted: %v", h.fake.cmds)

	// one restart per outage: a broken proxy must not cause a restart loop
	hang()
	h.fake.reset()
	heal()
	heal()
	heal()
	expect(t, !h.fake.saw(" restart"), "restarted again: %v", h.fake.cmds)
}
