package cliproxy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNormalizedRoutingRuntimeStateResetAware(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.Strategy = "Reset-Aware"
	cfg.Routing.SessionAffinity = true
	cfg.Routing.ResetAware = internalconfig.ResetAwareRoutingConfig{WeeklyThreshold: 90, RefreshInterval: "0", RefreshJitter: "30s"}

	state := normalizedRoutingRuntimeState(cfg)
	if state.strategy != resetAwareStrategy {
		t.Fatalf("strategy = %q, want %q", state.strategy, resetAwareStrategy)
	}
	if state.resetAware.weeklyThreshold != 90 || state.resetAware.refreshInterval != 0 || state.resetAware.refreshJitter != 30*time.Second {
		t.Fatalf("reset-aware settings = %+v", state.resetAware)
	}

	runtime := newResetAwareRuntime(filepath.Join(t.TempDir(), "config.yaml"))
	selector := newRoutingSelectorWithResetAware(state, runtime)
	resetAware, ok := coreauth.ResetAwareSelectorOf(selector)
	if !ok {
		t.Fatalf("selector %T does not wrap a reset-aware selector", selector)
	}
	if _, affinity := selector.(*coreauth.SessionAffinitySelector); !affinity {
		t.Fatalf("selector = %T, want session affinity around reset-aware", selector)
	}
	if got := resetAware.Options().WeeklyThreshold; got != 90 {
		t.Fatalf("weekly threshold = %v, want 90", got)
	}
	if got, want := resetAware.Tracker().StatePath(), filepath.Join(filepath.Dir(runtime.configPath), resetAwareDefaultStateFile); got != want {
		t.Fatalf("state path = %q, want %q", got, want)
	}
	if again, _ := coreauth.ResetAwareSelectorOf(newRoutingSelectorWithResetAware(state, runtime)); again.Tracker() != resetAware.Tracker() {
		t.Fatalf("a rebuilt selector must reuse the tracker so cached limits survive config reloads")
	}
}

func TestNormalizedRoutingRuntimeStateDefaultsUnchanged(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.ResetAware.WeeklyThreshold = 50
	state := normalizedRoutingRuntimeState(cfg)
	if state.strategy != "round-robin" || state.resetAware != (resetAwareSettings{}) {
		t.Fatalf("default strategy state = %+v; reset-aware settings must stay inert", state)
	}
	if _, ok := newRoutingSelector(state).(*coreauth.RoundRobinSelector); !ok {
		t.Fatalf("default selector changed")
	}
}

func TestApplyManagerConfigReloadsResetAwareSettings(t *testing.T) {
	runtime := newResetAwareRuntime(filepath.Join(t.TempDir(), "config.yaml"))
	service := &Service{coreManager: coreauth.NewManager(nil, nil, nil), resetAware: runtime}
	t.Cleanup(runtime.stop)
	apply := func(weeklyThreshold float64, sequence uint64, rebindModels ...string) (coreauth.Selector, *coreauth.ResetAwareSelector) {
		t.Helper()
		cfg := &internalconfig.Config{}
		cfg.Routing.Strategy = resetAwareStrategy
		cfg.Routing.SessionAffinity = true
		cfg.Routing.SessionAffinityRebindOnModels = rebindModels
		cfg.Routing.ResetAware = internalconfig.ResetAwareRoutingConfig{WeeklyThreshold: weeklyThreshold, RefreshInterval: "0"}
		if !service.applyManagerConfig(context.Background(), configCommit{cfg: cfg, sequence: sequence}) {
			t.Fatal("applyManagerConfig failed")
		}
		selector := service.coreManager.Selector()
		resetAware, ok := coreauth.ResetAwareSelectorOf(selector)
		if !ok {
			t.Fatalf("selector = %T, want reset-aware", selector)
		}
		return selector, resetAware
	}

	first, resetAware := apply(98, 1)
	tracker := resetAware.Tracker()
	if kept, _ := apply(98, 2, "pinned-model"); kept != first {
		t.Fatal("a rebind-on-models change must keep the selector and its session bindings")
	}
	_, changed := apply(90, 3, "pinned-model")
	if got := changed.Options().WeeklyThreshold; got != 90 {
		t.Fatalf("weekly threshold after reload = %v, want 90", got)
	}
	if changed.Tracker() != tracker {
		t.Fatal("a reload must keep cached limits")
	}
}
