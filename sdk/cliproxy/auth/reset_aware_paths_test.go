package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const resetAwarePathModel = "reset-aware-path-model"

func resetAwareTestManager(t *testing.T, sessionAffinity bool) (*Manager, time.Time) {
	t.Helper()
	now := time.Now().Truncate(time.Minute)
	var selector Selector = NewResetAwareSelector(NewResetAwareTracker(""), DefaultResetAwareOptions())
	if sessionAffinity {
		affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: selector, TTL: time.Hour})
		t.Cleanup(affinity.Stop)
		selector = affinity
	}
	manager := NewManager(nil, selector, nil)
	manager.RegisterExecutor(codexOnlyFailureExecutor{})
	for _, auth := range []*Auth{
		codexTestAuth("path-later", now, 10, 10, now.Add(120*time.Hour)),
		codexTestAuth("path-limited", now, 99, 10, now.Add(6*time.Hour)),
		codexTestAuth("path-soonest", now, 10, 60, now.Add(24*time.Hour)),
	} {
		auth.Metadata = map[string]any{"access_token": "synthetic"}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: resetAwarePathModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	return manager, now
}

// Every manager entry point that chooses a credential must honor the reset-aware order.
// Repeated picks would rotate if one of them fell back to the built-in scheduler.
func TestResetAwareAppliesToEveryManagerSelectionPath(t *testing.T) {
	paths := map[string]func(*Manager, map[string]struct{}) (*Auth, error){
		"pickNext": func(m *Manager, tried map[string]struct{}) (*Auth, error) {
			auth, _, err := m.pickNext(context.Background(), "codex", resetAwarePathModel, cliproxyexecutor.Options{}, tried)
			return auth, err
		},
		"pickNextMixed": func(m *Manager, tried map[string]struct{}) (*Auth, error) {
			auth, _, _, err := m.pickNextMixed(context.Background(), []string{"codex"}, resetAwarePathModel, cliproxyexecutor.Options{}, tried)
			return auth, err
		},
		"countTokens": func(m *Manager, tried map[string]struct{}) (*Auth, error) {
			opts := cliproxyexecutor.Options{}
			setCountTokensOperationMetadata(&opts, true)
			auth, _, _, err := m.pickNextMixedWithLazyDiscovery(context.Background(), []string{"codex"}, resetAwarePathModel, opts, tried)
			return auth, err
		},
		"downstreamWebsocket": func(m *Manager, tried map[string]struct{}) (*Auth, error) {
			auth, _, _, err := m.pickNextMixed(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), []string{"codex"}, resetAwarePathModel, cliproxyexecutor.Options{}, tried)
			return auth, err
		},
		"SelectAuthExcluding": func(m *Manager, tried map[string]struct{}) (*Auth, error) {
			return m.SelectAuthExcluding(context.Background(), "codex", resetAwarePathModel, cliproxyexecutor.Options{}, tried)
		},
	}
	for _, sessionAffinity := range []bool{false, true} {
		for name, pick := range paths {
			manager, _ := resetAwareTestManager(t, sessionAffinity)
			for range 3 {
				auth, errPick := pick(manager, nil)
				if errPick != nil || auth == nil || auth.ID != "path-soonest" {
					t.Fatalf("%s (affinity=%t) picked %v, %v; want path-soonest", name, sessionAffinity, auth, errPick)
				}
			}
			auth, errPick := pick(manager, map[string]struct{}{"path-soonest": {}})
			if errPick != nil || auth == nil || auth.ID != "path-later" {
				t.Fatalf("%s (affinity=%t) retried on %v, %v; want path-later over the limited account", name, sessionAffinity, auth, errPick)
			}
		}
		manager, _ := resetAwareTestManager(t, sessionAffinity)
		for range 3 {
			if auth, errPick := manager.SelectAuthByKind(context.Background(), "codex", "", AuthKindOAuth, cliproxyexecutor.Options{}); errPick != nil || auth.ID != "path-soonest" {
				t.Fatalf("SelectAuthByKind (affinity=%t) picked %v, %v; want path-soonest", sessionAffinity, auth, errPick)
			}
			if auth, errPick := manager.SelectAuthWithCredentialPolicy(context.Background(), "codex", resetAwarePathModel, CredentialPolicyCodexAlphaSearchV1, cliproxyexecutor.Options{}); errPick != nil || auth.ID != "path-soonest" {
				t.Fatalf("SelectAuthWithCredentialPolicy (affinity=%t) picked %v, %v; want path-soonest", sessionAffinity, auth, errPick)
			}
		}
	}
}

func TestResetAwareSkipsCooledAccountThroughManager(t *testing.T) {
	manager, now := resetAwareTestManager(t, true)
	manager.MarkResult(context.Background(), Result{
		AuthID: "path-soonest", Provider: "codex", Model: resetAwarePathModel,
		Error: &Error{HTTPStatus: 429, Message: "usage limit reached"}, RetryAfter: new(time.Hour),
	})
	auth, _, _, errPick := manager.pickNextMixed(context.Background(), []string{"codex"}, resetAwarePathModel, cliproxyexecutor.Options{}, nil)
	if errPick != nil || auth.ID != "path-later" {
		t.Fatalf("picked %v, %v at %v; want path-later while path-soonest cools down", auth, errPick, now)
	}
}

// The "never" policy pins a session to its account, so crossing a threshold must not turn
// into a refusal while the account still works. New sessions keep avoiding it.
func TestResetAwareNeverRebindKeepsAccountOverThreshold(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	configs := map[string]SessionAffinityConfig{
		"global":    {RebindOn: SessionAffinityRebindOnNever},
		"per-model": {RebindOnModels: []string{"gpt-test"}},
	}
	for name, config := range configs {
		authA := codexTestAuth("acct-a", now, 10, 40, now.Add(24*time.Hour))
		authB := codexTestAuth("acct-b", now, 10, 40, now.Add(72*time.Hour))
		auths := []*Auth{authA, authB}
		config.Fallback = fixedResetAwareSelector(now, DefaultResetAwareOptions())
		config.TTL = time.Hour
		affinity := NewSessionAffinitySelectorWithConfig(config)
		t.Cleanup(affinity.Stop)
		session := func(id string) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: id}}
		}
		if got := mustPick(t, affinity, "gpt-test", session("session-1"), auths); got != "acct-a" {
			t.Fatalf("%s: new session picked %q, want acct-a", name, got)
		}
		authA.Quota = QuotaState{ObservedAt: now.Add(time.Minute), Signals: codexSignals(99, 40, now.Add(2*time.Hour), now.Add(24*time.Hour))}
		if got := mustPick(t, affinity, "gpt-test", session("session-1"), auths); got != "acct-a" {
			t.Fatalf("%s: pinned session moved to %q, want acct-a", name, got)
		}
		if got := mustPick(t, affinity, "gpt-test", session("session-2"), auths); got != "acct-b" {
			t.Fatalf("%s: new session picked %q, want acct-b below the threshold", name, got)
		}
		authA.Unavailable = true
		authA.NextRetryAfter = time.Now().Add(time.Hour)
		_, errPick := affinity.Pick(context.Background(), "codex", "gpt-test", session("session-1"), auths)
		var authErr *Error
		if !errors.As(errPick, &authErr) {
			t.Fatalf("%s: pinned session on an unavailable account returned %v, want upstream's refusal", name, errPick)
		}
	}
}
