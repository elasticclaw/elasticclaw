package hub

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

const ciPassedEventDetail = `{"repo":"acme/app","prNumber":7,"url":"https://github.com/acme/app/pull/7","headSha":"head-1"}`

func insertCIPassedRouteEvent(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	insertLifecycleRouteEvent(t, db, id+"-started", taskRunEventAgentStarted)
	insertSlackTestEvent(t, db, id, "route-run", taskRunEventPRCIPassed, 1760000000020,
		"https://github.com/acme/app/pull/7", "", ciPassedEventDetail)
}

func TestEnabledLifecycleEventTypesPRCIPassedIsOptIn(t *testing.T) {
	cases := []struct {
		name string
		lc   *types.LifecycleNotificationsConfig
		want bool
	}{
		{"no config", nil, false},
		{"legacy via", &types.LifecycleNotificationsConfig{Via: "slack"}, false},
		{"legacy via with toggle", &types.LifecycleNotificationsConfig{Via: "slack",
			Events: &types.LifecycleEventToggles{PRCIPassed: boolPtr(true)}}, true},
		{"route without events list", &types.LifecycleNotificationsConfig{Routes: []types.LifecycleRoute{{Via: "slack"}}}, false},
		{"route listing it", &types.LifecycleNotificationsConfig{Routes: []types.LifecycleRoute{
			{Via: "slack", Events: []string{taskRunEventPRCIPassed}}}}, true},
		{"route listing it but toggle off", &types.LifecycleNotificationsConfig{
			Routes: []types.LifecycleRoute{{Via: "slack", Events: []string{taskRunEventPRCIPassed}}},
			Events: &types.LifecycleEventToggles{PRCIPassed: boolPtr(false)}}, false},
	}
	for _, tc := range cases {
		if got := enabledLifecycleEventTypes(tc.lc)[taskRunEventPRCIPassed]; got != tc.want {
			t.Errorf("%s: pr_ci_passed enabled = %v, want %v", tc.name, got, tc.want)
		}
	}
	// The opt-in must not change any other category's default.
	if enabled := enabledLifecycleEventTypes(nil); !enabled[taskRunEventPROpened] || !enabled[taskRunEventAgentStarted] {
		t.Fatalf("default categories = %v", enabled)
	}
}

// A legacy single-`via` config must not start sending a second message per PR
// until the operator turns pr_ci_passed on.
func TestLifecyclePRCIPassedLegacyViaNeedsToggle(t *testing.T) {
	fake := newFakeSlackServer(t)
	s, db := newSlackNotifierTestServer(t, fake.server.URL, nil)
	insertCIPassedRouteEvent(t, db, "ci-muted")
	setSlackWatermark(t, s, 0)
	s.lifecycleNotifierTick()
	if fake.count() != 1 || strings.Contains(fake.request(0).Fallback, "CI passed") {
		t.Fatalf("legacy via sent %d messages, want only agent_started", fake.count())
	}
	if status, ok := slackDeliveryStatus(t, db, "ci-muted"); !ok || status != notificationDeliveryStatusSkipped {
		t.Fatalf("pr_ci_passed delivery = %q, %v; want parked as skipped", status, ok)
	}

	s.mu.Lock()
	s.hubCfg.Notifications.Lifecycle.Events = &types.LifecycleEventToggles{PRCIPassed: boolPtr(true)}
	s.mu.Unlock()
	insertSlackTestEvent(t, db, "ci-on", "route-run", taskRunEventPRCIPassed, 1760000000030,
		"https://github.com/acme/app/pull/7", "", ciPassedEventDetail)
	s.lifecycleNotifierTick()
	if fake.count() != 2 {
		t.Fatalf("enabled pr_ci_passed sent %d messages in total, want 2", fake.count())
	}
	if msg := fake.request(1).Fallback; !strings.Contains(msg, "CI passed") || !strings.Contains(msg, "acme/app#7") {
		t.Fatalf("pr_ci_passed message = %q", msg)
	}
}

func TestLifecyclePRCIPassedRouteAllowListOptsIn(t *testing.T) {
	fake := newFakeSlackServer(t)
	routes := []types.LifecycleRoute{{Via: "all"}, {Via: "ci", Events: []string{taskRunEventPRCIPassed}}}
	s, db := newSlackNotifierRoutesTestServer(t, fake.server.URL, routes)
	insertCIPassedRouteEvent(t, db, "ci-route")
	setSlackWatermark(t, s, 0)
	s.lifecycleNotifierTick()
	if _, ok := routeDeliveryStatus(t, db, "ci-route", "ci"); !ok {
		t.Fatal("route listing pr_ci_passed did not receive it")
	}
	if _, ok := routeDeliveryStatus(t, db, "ci-route", "all"); ok {
		t.Fatal("route without an events list received pr_ci_passed while its toggle is unset")
	}
	if _, ok := routeDeliveryStatus(t, db, "ci-route-started", "ci"); ok {
		t.Fatal("route listing only pr_ci_passed received agent_started")
	}

	// With the toggle on, routes without an events list receive it too.
	s.mu.Lock()
	s.hubCfg.Notifications.Lifecycle.Events = &types.LifecycleEventToggles{PRCIPassed: boolPtr(true)}
	s.mu.Unlock()
	insertSlackTestEvent(t, db, "ci-route-on", "route-run", taskRunEventPRCIPassed, 1760000000030,
		"https://github.com/acme/app/pull/7", "", ciPassedEventDetail)
	s.lifecycleNotifierTick()
	for _, via := range []string{"all", "ci"} {
		if _, ok := routeDeliveryStatus(t, db, "ci-route-on", via); !ok {
			t.Fatalf("route %q did not receive pr_ci_passed with the toggle on", via)
		}
	}

	// An explicit false mutes it everywhere, the listing route included.
	s.mu.Lock()
	s.hubCfg.Notifications.Lifecycle.Events = &types.LifecycleEventToggles{PRCIPassed: boolPtr(false)}
	s.mu.Unlock()
	sent := fake.count()
	insertSlackTestEvent(t, db, "ci-route-off", "route-run", taskRunEventPRCIPassed, 1760000000040,
		"https://github.com/acme/app/pull/7", "", ciPassedEventDetail)
	s.lifecycleNotifierTick()
	if fake.count() != sent {
		t.Fatalf("muted pr_ci_passed sent %d messages", fake.count()-sent)
	}
}
