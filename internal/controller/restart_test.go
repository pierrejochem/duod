package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pierrejochem/duod/internal/config"
	"github.com/pierrejochem/duod/internal/state"
)

func (f *fakeDocker) isRunning(project string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running[project]
}

// analysisHarness deploys v1 to blue and leaves v2 paused on green, with a
// post-promotion analysis whose public URL is served by *handler.
func analysisHarness(t *testing.T, handler *http.HandlerFunc) (h *harness, v1, v2 string) {
	t.Helper()
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*handler)(w, r) }))
	t.Cleanup(public.Close)
	h = newHarness(t, func(a *config.App) {
		a.Strategy.PostPromotionAnalysis = &config.PostPromotionAnalysis{
			URL:              public.URL,
			Duration:         config.Duration{Duration: 100 * time.Millisecond},
			Interval:         config.Duration{Duration: 10 * time.Millisecond},
			FailureThreshold: 2,
			ExpectStatus:     200,
		}
	})
	v1 = h.repo.commit("v1", good)
	h.sync()
	v2 = h.repo.commit("v2", good+"# v2\n")
	st := h.sync()
	expect(t, st.Phase == state.PhasePaused, "v2 should be paused: %s %s", st.Phase, st.Message)
	return h, v1, v2
}

func ok(http.ResponseWriter, *http.Request) {}

func unhealthy(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusInternalServerError)
}

// promoteAndShutDown promotes and cancels duod's context during the analysis.
func promoteAndShutDown(t *testing.T, h *harness, handler *http.HandlerFunc) {
	t.Helper()
	ctx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	*handler = func(http.ResponseWriter, *http.Request) { shutdown() }
	_ = h.app.Promote(ctx)
}

func TestShutdownDuringPostPromotionAnalysisKeepsNewSlot(t *testing.T) {
	handler := http.HandlerFunc(ok)
	h, v1, v2 := analysisHarness(t, &handler)

	promoteAndShutDown(t, h, &handler)

	st := h.app.Snapshot()
	expect(t, h.proxyRoutesTo(h.green), "proxy must still route to green")
	expect(t, h.fake.isRunning("shop-green"), "the routed slot must keep running")
	expect(t, st.FailedRevision == "", "a shutdown is not a failed revision: %s", st.FailureReason)

	// after the restart the analysis is run again and the promotion finishes
	handler = ok
	h.restart()
	st = h.tick()
	expect(t, st.Phase == state.PhaseHealthy, "phase = %s (%s)", st.Phase, st.Message)
	expect(t, st.ActiveSlot == state.Green && st.ActiveRevision == v2, "active = %s@%s", st.ActiveSlot, st.ActiveRevision)
	expect(t, st.PreviousSlot == state.Blue && st.PreviousRevision == v1, "previous = %s@%s", st.PreviousSlot, st.PreviousRevision)
	expect(t, !st.ScaleDownAt.IsZero(), "scale down should be scheduled")
}

func TestResumedAnalysisStartsPreviousSlotBeforeRollback(t *testing.T) {
	handler := http.HandlerFunc(ok)
	h, v1, v2 := analysisHarness(t, &handler)
	promoteAndShutDown(t, h, &handler)

	h.fake.kill("shop-blue") // e.g. the host rebooted
	handler = unhealthy
	h.restart()
	st := h.tick()

	expect(t, st.ActiveSlot == state.Blue && st.ActiveRevision == v1, "active = %s@%s", st.ActiveSlot, st.ActiveRevision)
	expect(t, st.FailedRevision == v2, "failed = %s", st.FailedRevision)
	expect(t, h.proxyRoutesTo(h.blue), "proxy should route back to blue")
	expect(t, h.fake.isRunning("shop-blue"), "rollback target must be started")
}

func TestFailedAutoRollbackKeepsServingSlot(t *testing.T) {
	handler := http.HandlerFunc(ok)
	h, v1, v2 := analysisHarness(t, &handler)
	handler = func(w http.ResponseWriter, r *http.Request) {
		h.fake.mu.Lock()
		h.fake.failApache = true // the switch back is going to fail
		h.fake.mu.Unlock()
		unhealthy(w, r)
	}

	err := h.app.Promote(context.Background())

	st := h.app.Snapshot()
	expect(t, err != nil, "promote should report the failed analysis")
	expect(t, h.proxyRoutesTo(h.green), "proxy still routes to green")
	expect(t, h.fake.isRunning("shop-green"), "the routed slot must keep running")
	expect(t, st.ActiveSlot == state.Green && st.ActiveRevision == v2, "state must match the proxy: %s@%s", st.ActiveSlot, st.ActiveRevision)
	expect(t, st.PreviousSlot == state.Blue && st.PreviousRevision == v1, "previous = %s@%s", st.PreviousSlot, st.PreviousRevision)
	expect(t, st.ScaleDownAt.IsZero(), "the rollback target must not be stopped")
	expect(t, st.Phase == state.PhaseDegraded && st.FailedRevision == v2, "phase = %s failed = %s", st.Phase, st.FailedRevision)
}

// crashAfterSwitch leaves what a kill between the proxy write and the state
// save leaves behind: traffic on green, state still saying "deploying green".
func crashAfterSwitch(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, nil)
	h.repo.commit("v1", good)
	h.sync()
	h.repo.commit("v2", good+"# v2\n")
	h.sync()

	a := h.app
	data := a.proxyData()
	data.Active, data.Preview, data.Previous = data.Preview, a.pslot("", ""), data.Active
	expect(t, a.px.Apply(context.Background(), data) == nil, "apply")
	a.st.Phase = state.PhaseProgressing
	a.publish()
	expect(t, h.proxyRoutesTo(h.green), "setup: proxy should route to green")
	h.restart()
	return h
}

func TestRedoneRolloutSwitchesBackBeforeTeardown(t *testing.T) {
	h := crashAfterSwitch(t)
	routedAtTeardown := false
	h.fake.onDown = func(project string) {
		if project == "shop-green" && h.proxyRoutesTo(h.green) {
			routedAtTeardown = true
		}
	}

	h.tick()

	expect(t, !routedAtTeardown, "green was removed while it was serving traffic")
}

func TestRedoneRolloutKeepsSlotWhenSwitchBackFails(t *testing.T) {
	h := crashAfterSwitch(t)
	h.fake.failApache = true
	removed := false
	h.fake.onDown = func(project string) { removed = removed || project == "shop-green" }

	h.tick()

	expect(t, !removed, "green was removed while it was serving traffic")
	expect(t, h.fake.isRunning("shop-green"), "the routed slot must keep running")
}

func TestShutdownDuringRolloutDoesNotFailTheRevision(t *testing.T) {
	h := newHarness(t, nil)
	h.repo.commit("v1", good)
	h.sync()
	v2 := h.repo.commit("v2", good+"# v2\n")

	ctx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	h.fake.onUp = func(string) { shutdown() }
	h.app.Refresh()
	h.app.reconcile(ctx)

	st := h.app.Snapshot()
	expect(t, st.FailedRevision == "", "a shutdown is not a failed revision: %s", st.FailureReason)
	expect(t, h.proxyRoutesTo(h.blue), "traffic must stay on blue")

	// the rollout is redone after the restart
	h.fake.onUp = nil
	h.restart()
	st = h.tick()
	expect(t, st.Phase == state.PhasePaused, "phase = %s (%s)", st.Phase, st.Message)
	expect(t, st.PreviewSlot == state.Green && st.PreviewRevision == v2, "preview = %s@%s", st.PreviewSlot, st.PreviewRevision)
}

func TestAbortDuringRolloutStillFailsTheRevision(t *testing.T) {
	h := newHarness(t, nil)
	h.repo.commit("v1", good)
	h.sync()
	v2 := h.repo.commit("v2", good+"# v2\n")
	h.fake.onUp = func(string) { _ = h.app.Abort(context.Background()) }

	st := h.sync()

	expect(t, st.FailedRevision == v2 && st.FailureReason == "aborted by user", "failed = %s (%s)", st.FailedRevision, st.FailureReason)
	expect(t, st.PreviewSlot == "" && !h.fake.isRunning("shop-green"), "preview must be torn down")
}
