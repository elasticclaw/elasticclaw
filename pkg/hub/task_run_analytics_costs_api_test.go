package hub

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTaskRunAnalyticsCostsAggregatesFiltersAndTenantScope(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "eng", "gpt-5", 10, 100)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now.AddDate(0, 0, -1), "eng", "gpt-5", 5, 50)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now.AddDate(0, 0, -5), "eng", "gpt-5", 7, 70)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now.AddDate(0, 0, -20), "eng", "gpt-5", 3, 30)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "other", "gpt-4", 100, 1000)
	seedTaskRunAnalyticsUsage(t, db, "other-tenant-id", now, "eng", "gpt-5", 1000, 10000)

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id", Workspace: []string{"eng"}, Model: []string{"gpt-5"}}, now, 30, "", "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if response.Today.CostUsd != 10 || response.Today.TotalTokens != 100 || response.Week.CostUsd != 22 || response.Month.CostUsd != 22 {
		t.Fatalf("unexpected aggregates: %#v", response)
	}
	if response.Today.DeltaPctVsYesterday == nil || *response.Today.DeltaPctVsYesterday != 100 {
		t.Fatalf("unexpected delta: %#v", response.Today.DeltaPctVsYesterday)
	}
	if len(response.DailySeries) != 31 || response.DailySeries[0].Date != "2026-06-15" || response.DailySeries[0].CostUsd != 0 || response.DailySeries[30].CostUsd != 10 {
		t.Fatalf("unexpected daily series: %#v", response.DailySeries)
	}

	// The provider breakdown reads run-scoped usage: runs outside the
	// workspace/model filters and other tenants' runs must not be counted.
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "eng-gpt-5", "eng", "gpt-5", now)
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "other-workspace", "other", "gpt-5", now)
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "other-model", "eng", "claude-sonnet-4-6", now)
	insertTaskRunAnalyticsCostRun(t, db, "other-tenant-id", "other-tenant", "eng", "gpt-5", now)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "eng-gpt-5", "s1", "openai", "gpt-5", now, 10, 100)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "other-workspace", "s1", "anthropic", "claude-sonnet-4-6", now, 20, 200)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "other-model", "s1", "anthropic", "claude-sonnet-4-6", now, 30, 300)
	seedTaskRunAnalyticsProviderUsage(t, db, "other-tenant-id", "other-tenant", "s1", "openai", "gpt-5", now, 1000, 10000)
	response, err = s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id", Workspace: []string{"eng"}, Model: []string{"gpt-5"}}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []taskRunAnalyticsProviderCost{{Provider: "openai", CostUsd: 10, TotalTokens: 100, RunCount: 1}}
	wantModels := []taskRunAnalyticsProviderModelCost{{Provider: "openai", Model: "gpt-5", CostUsd: 10, TotalTokens: 100, RunCount: 1}}
	if !reflect.DeepEqual(response.ByProvider, wantProviders) || !reflect.DeepEqual(response.ByModel, wantModels) {
		t.Fatalf("filtered breakdown = %+v / %+v, want only the eng gpt-5 run", response.ByProvider, response.ByModel)
	}
}

func TestTaskRunAnalyticsCostsDeltaAndProjection(t *testing.T) {
	t.Run("null delta and no data projection", func(t *testing.T) {
		s, db := newTaskRunAnalyticsAPITestServer(t)
		now := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
		response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "", "ledger")
		if err != nil || response.ProjectedMonth != nil {
			t.Fatalf("response = %#v, err = %v", response, err)
		}
		seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "eng", "gpt-5", 2, 20)
		response, err = s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "", "ledger")
		if err != nil || response.Today.DeltaPctVsYesterday != nil {
			t.Fatalf("response = %#v, err = %v", response, err)
		}
	})
	for _, test := range []struct {
		name  string
		now   time.Time
		costs []float64
		want  string
	}{
		{"low", time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC), []float64{10, 10, 10, 10, 10, 10, 10}, "low"},
		{"medium at 7 complete days", time.Date(2026, time.July, 8, 0, 0, 0, 0, time.UTC), []float64{1, 100, 1, 100, 1, 100, 1}, "medium"},
		{"high at 14 complete days", time.Date(2026, time.July, 15, 0, 0, 0, 0, time.UTC), []float64{10, 10, 10, 10, 10, 10, 10}, "high"},
		{"medium downgrade from high variance", time.Date(2026, time.July, 20, 0, 0, 0, 0, time.UTC), []float64{1, 100, 1, 100, 1, 100, 1}, "medium"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, db := newTaskRunAnalyticsAPITestServer(t)
			for i, cost := range test.costs {
				seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", test.now.AddDate(0, 0, -7+i), "eng", "gpt-5", cost, 1)
			}
			response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, test.now, 30, "", "ledger")
			if err != nil || response.ProjectedMonth == nil || response.ProjectedMonth.Confidence != test.want {
				t.Fatalf("response = %#v, err = %v", response, err)
			}
		})
	}
}

func TestTaskRunAnalyticsCostsProjectionTreatsTodayAsFullDay(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	for day := now.AddDate(0, 0, -7); day.Before(now); day = day.AddDate(0, 0, 1) {
		seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", day, "eng", "gpt-5", 10, 1)
	}
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "eng", "gpt-5", 2, 1)

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "", "ledger")
	if err != nil || response.ProjectedMonth == nil {
		t.Fatalf("response = %#v, err = %v", response, err)
	}
	if response.Month.CostUsd != 72 || response.ProjectedMonth.CostUsd != 240 {
		t.Fatalf("month = %v, projected month = %v", response.Month.CostUsd, response.ProjectedMonth.CostUsd)
	}
}

func TestTaskRunAnalyticsProjectionConfidenceUsesSampleStandardDeviation(t *testing.T) {
	costs := []float64{36.5, 100, 100, 100, 100, 100, 163.5}
	if got := taskRunAnalyticsProjectionConfidence(14, costs, averageTaskRunAnalyticsCosts(costs)); got != "medium" {
		t.Fatalf("confidence = %q, want medium", got)
	}
}

func TestTaskRunAnalyticsCostsHandler(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", time.Now().UTC(), "eng", "gpt-5", 12.5, 123)
	rr := requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?scope=ledger", "test-token")
	var response taskRunAnalyticsCostsResponse
	decodeTaskRunAnalyticsAPI(t, rr, &response)
	if response.Today.CostUsd != 12.5 || response.Today.TotalTokens != 123 {
		t.Fatalf("unexpected handler response: %#v", response.Today)
	}
}

func TestTaskRunAnalyticsCostsDefaultScopeExcludesIneligibleRunsLedgerIncludesAll(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "eligible", AttemptID: "eligible-attempt", ClawID: "eligible-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: now.UnixMilli()})
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "ineligible", AttemptID: "ineligible-attempt", ClawID: "ineligible-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: now.UnixMilli(), AnalyticsEnabled: boolPtr(false)})
	seedTaskRunAnalyticsRunUsage(t, db, "eligible", now, 12, 120)
	seedTaskRunAnalyticsRunUsage(t, db, "ineligible", now, 34, 340)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "eligible-ledger", "gpt-5", 12, 120)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "ineligible-ledger", "gpt-5", 34, 340)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "untracked-ledger", "gpt-5", 56, 560)

	filters := taskRunAnalyticsFilters{TenantID: "test-tenant-id"}
	response, err := s.readTaskRunAnalyticsCostsWithOptions(filters, now, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if response.Today.CostUsd != 12 {
		t.Fatalf("default scope cost = %v, want eligible run cost 12", response.Today.CostUsd)
	}
	response, err = s.readTaskRunAnalyticsCostsWithOptions(filters, now, 1, "", "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if response.Today.CostUsd != 102 {
		t.Fatalf("ledger scope cost = %v, want full ledger cost 102", response.Today.CostUsd)
	}
}

func TestTaskRunAnalyticsCostsRunFiltersUseUsageByRun(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	startedAt := now.AddDate(0, 0, -1).UnixMilli()
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "included", AttemptID: "included-attempt", ClawID: "included-claw", TenantID: "test-tenant-id", Status: taskRunStatusFailed, OwnerType: taskRunOwnerFactory, Workspace: "eng", Factory: "factory", Repo: "acme/included", Model: "gpt-5", StartedAt: startedAt, FailureType: taskRunFailureTimeout})
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "excluded", AttemptID: "excluded-attempt", ClawID: "excluded-claw", TenantID: "test-tenant-id", Status: taskRunStatusClean, OwnerType: taskRunOwnerFactory, Workspace: "eng", Factory: "factory", Repo: "acme/excluded", Model: "gpt-5", StartedAt: startedAt})
	seedTaskRunAnalyticsRunUsage(t, db, "included", now, 12, 120)
	seedTaskRunAnalyticsRunUsage(t, db, "excluded", now, 99, 990)

	response, err := s.readTaskRunAnalyticsCosts(taskRunAnalyticsFilters{TenantID: "test-tenant-id", Status: []string{taskRunStatusFailed}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if response.Today.CostUsd != 12 || response.Today.TotalTokens != 120 || response.DailySeries[len(response.DailySeries)-1].RunCount != 1 {
		t.Fatalf("run-filtered costs and daily run count disagree: %#v", response)
	}
	if response.Prior.PeriodCostUsd != 0 {
		t.Fatalf("prior cost included filtered-out usage: %#v", response.Prior)
	}
}

func TestTaskRunAnalyticsCostsModelFilteredRunsRetainAllUsageModels(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "multi-model", AttemptID: "multi-model-attempt", ClawID: "multi-model-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "claude-fable-5", StartedAt: now.UnixMilli()})
	seedTaskRunAnalyticsRunUsageWithModel(t, db, "multi-model", "claude-session", "claude-fable-5", now, 7, 70)
	seedTaskRunAnalyticsRunUsageWithModel(t, db, "multi-model", "gpt-session", "gpt-5.6", now, 5, 50)

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id", Model: []string{"claude-fable-5"}, FromStartedAt: now.UnixMilli(), ToStartedAt: now.UnixMilli()}, now, 0, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	if response.Today.CostUsd != 12 || len(response.DailySeries) != 1 || response.DailySeries[0].CostUsd != 12 || response.DailySeries[0].RunCount != 1 {
		t.Fatalf("model-filtered daily costs = %#v, want full cost 12", response)
	}
	modelCosts := map[string]float64{}
	for _, series := range response.SeriesByModel {
		for _, daily := range series.DailySeries {
			modelCosts[series.Model] += daily.CostUsd
		}
	}
	if modelCosts["claude-fable-5"] != 7 || modelCosts["gpt-5.6"] != 5 {
		t.Fatalf("model series = %#v, want claude-fable-5=7 and gpt-5.6=5", modelCosts)
	}
}

func TestTaskRunAnalyticsCostsUseRunFiltersDetectsEligibilityFilters(t *testing.T) {
	for _, test := range []struct {
		name string
		f    taskRunAnalyticsFilters
		want bool
	}{
		{name: "no filters", want: false},
		{name: "requires PR", f: taskRunAnalyticsFilters{RequiresPR: boolPtr(true)}, want: true},
		{name: "analytics enabled", f: taskRunAnalyticsFilters{AnalyticsEnabled: boolPtr(true)}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := taskRunAnalyticsCostsUseRunFilters(test.f); got != test.want {
				t.Fatalf("taskRunAnalyticsCostsUseRunFilters(%#v) = %v, want %v", test.f, got, test.want)
			}
		})
	}
}

func TestTaskRunAnalyticsCostsIncludesCrossDayUsage(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	filters := taskRunAnalyticsFilters{TenantID: "test-tenant-id", Status: []string{taskRunStatusFailed}}
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "cross-day", AttemptID: "cross-day-attempt", ClawID: "cross-day-claw", TenantID: "test-tenant-id", Status: taskRunStatusFailed, OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: now.Add(-time.Hour).UnixMilli()})
	seedTaskRunAnalyticsRunUsage(t, db, "cross-day", now.AddDate(0, 0, 1), 12, 120)

	response, err := s.readTaskRunAnalyticsCosts(filters, now)
	if err != nil {
		t.Fatal(err)
	}
	last := response.DailySeries[len(response.DailySeries)-1]
	if response.Today.CostUsd != 12 || response.Today.TotalTokens != 120 || last.CostUsd != 12 || last.TotalTokens != 120 || last.RunCount != 1 || response.Week.CostUsd != 12 || response.Month.CostUsd != 12 {
		t.Fatalf("cross-day usage was not folded into today: %#v", response)
	}

	byModel, err := s.readTaskRunAnalyticsCostsWithOptions(filters, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(byModel.SeriesByModel) != 1 {
		t.Fatalf("series by model = %#v", byModel.SeriesByModel)
	}
	modelLast := byModel.SeriesByModel[0].DailySeries[len(byModel.SeriesByModel[0].DailySeries)-1]
	if byModel.SeriesByModel[0].Model != "gpt-5" || modelLast.CostUsd != 12 || modelLast.TotalTokens != 120 {
		t.Fatalf("cross-day model usage was not folded into today: %#v", byModel.SeriesByModel)
	}

	priorEnd := now.AddDate(0, 0, -31).Truncate(24 * time.Hour)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "prior-cross-day", AttemptID: "prior-cross-day-attempt", ClawID: "prior-cross-day-claw", TenantID: "test-tenant-id", Status: taskRunStatusFailed, OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: priorEnd.UnixMilli()})
	seedTaskRunAnalyticsRunUsage(t, db, "prior-cross-day", priorEnd.AddDate(0, 0, 1), 7, 70)
	response, err = s.readTaskRunAnalyticsCosts(filters, now)
	if err != nil {
		t.Fatal(err)
	}
	if response.Prior.PeriodCostUsd != 7 {
		t.Fatalf("prior cross-day usage was dropped: %#v", response.Prior)
	}
}

func TestTaskRunAnalyticsCostsExplicitRangeIncludesPriorPeriodRunUsage(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	currentStart := now.AddDate(0, 0, -2).Truncate(24 * time.Hour)
	currentEnd := now.Truncate(24 * time.Hour)
	priorDay := currentStart.AddDate(0, 0, -2)

	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "current-period", AttemptID: "current-period-attempt", ClawID: "current-period-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: currentEnd.UnixMilli()})
	seedTaskRunAnalyticsRunUsage(t, db, "current-period", currentEnd, 10, 100)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "prior-period", AttemptID: "prior-period-attempt", ClawID: "prior-period-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Factory: "factory", Model: "gpt-5", StartedAt: priorDay.UnixMilli()})
	seedTaskRunAnalyticsRunUsage(t, db, "prior-period", priorDay, 5, 50)

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{
		TenantID:      "test-tenant-id",
		FromStartedAt: currentStart.UnixMilli(),
		ToStartedAt:   currentEnd.UnixMilli(),
	}, now, 30, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if response.Prior.PeriodCostUsd != 5 || response.PriorPeriodCostUsd == nil || *response.PriorPeriodCostUsd != 5 {
		t.Fatalf("prior period cost = %#v, want 5", response)
	}
	if response.Today.CostUsd != 10 || response.Month.CostUsd != 10 {
		t.Fatalf("current-period totals = %#v, want only cost 10", response)
	}
}

func TestTaskRunAnalyticsCostsToOnlyRangeAndInvalidRange(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	to := now.AddDate(0, 0, -10).Truncate(24 * time.Hour)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", to.AddDate(0, 0, -2), "eng", "gpt-5", 7, 70)
	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id", ToStartedAt: to.UnixMilli()}, now, 2, "", "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if len(response.DailySeries) != 3 || response.DailySeries[0].Date != "2026-07-03" || response.DailySeries[2].Date != "2026-07-05" || response.DailySeries[0].CostUsd != 7 {
		t.Fatalf("to-only range was not anchored to to: %#v", response.DailySeries)
	}
	_, err = s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id", FromStartedAt: now.UnixMilli(), ToStartedAt: now.AddDate(0, 0, -1).UnixMilli()}, now, 30, "", "ledger")
	if err != errTaskRunAnalyticsInvalidCostRange {
		t.Fatalf("invalid range error = %v, want %v", err, errTaskRunAnalyticsInvalidCostRange)
	}
	rr := requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?from="+now.Format(time.RFC3339)+"&to="+now.AddDate(0, 0, -1).Format(time.RFC3339)+"&scope=ledger", "test-token")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid range status = %d, body = %s", rr.Code, rr.Body.String())
	}
}

func TestTaskRunAnalyticsRunUsageFields(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "usage", AttemptID: "usage-attempt", ClawID: "usage-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Workspace: "eng", Factory: "factory", StartedAt: 1, InputTokens: 10, OutputTokens: 20, TotalTokens: 30, EstimatedCostUsd: 1.25, UsageUpdatedAt: 1, IssueTitle: "Fix the thing"})
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: "zero", AttemptID: "zero-attempt", ClawID: "zero-claw", TenantID: "test-tenant-id", OwnerType: taskRunOwnerFactory, Workspace: "eng", Factory: "factory", StartedAt: 2})
	rr := requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/runs", "test-token")
	var response taskRunAnalyticsRunsResponse
	decodeTaskRunAnalyticsAPI(t, rr, &response)
	if len(response.Runs) != 2 || response.Runs[0].RunID != "zero" || response.Runs[1].InputTokens == nil || *response.Runs[1].InputTokens != 10 || response.Runs[1].OutputTokens == nil || *response.Runs[1].OutputTokens != 20 || response.Runs[1].TotalTokens == nil || *response.Runs[1].TotalTokens != 30 || response.Runs[1].EstimatedCostUsd == nil || *response.Runs[1].EstimatedCostUsd != 1.25 || response.Runs[1].IssueTitle != "Fix the thing" {
		t.Fatalf("unexpected usage fields: %#v", response.Runs)
	}
	if strings.Contains(rr.Body.String(), `"inputTokens":0`) || strings.Contains(rr.Body.String(), `"issueTitle":""`) {
		t.Fatalf("zero usage fields were not omitted: %s", rr.Body.String())
	}
	detailRR := requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/runs/usage", "test-token")
	var detail taskRunAnalyticsRunDetailResponse
	decodeTaskRunAnalyticsAPI(t, detailRR, &detail)
	if detail.Run.TotalTokens == nil || *detail.Run.TotalTokens != 30 || detail.Run.IssueTitle != "Fix the thing" {
		t.Fatalf("unexpected detail usage fields: %#v", detail.Run)
	}
}

func seedTaskRunAnalyticsUsage(t *testing.T, db *sql.DB, tenant string, day time.Time, workspace, model string, cost float64, tokens int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO usage_daily(tenant_id, day, workspace_name, factory_name, workflow_name, model, total_tokens, cost_usd, updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, tenant, day.UTC().Format("2006-01-02"), workspace, "factory", "workflow", model, tokens, cost, 1)
	if err != nil {
		t.Fatal(err)
	}
}

func seedTaskRunAnalyticsRunUsage(t *testing.T, db *sql.DB, runID string, day time.Time, cost float64, tokens int64) {
	seedTaskRunAnalyticsRunUsageWithModel(t, db, runID, "session-"+runID, "gpt-5", day, cost, tokens)
}

func seedTaskRunAnalyticsRunUsageWithModel(t *testing.T, db *sql.DB, runID, sessionKey, model string, day time.Time, cost float64, tokens int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO task_run_usage(id, tenant_id, run_id, session_key, model, committed_total_tokens, committed_cost_usd, usage_day, first_seen_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, "usage-"+runID+"-"+sessionKey, "test-tenant-id", runID, sessionKey, model, tokens, cost, day.Format("2006-01-02"), day.UnixMilli(), day.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
}

func TestTaskRunAnalyticsCostsApproximateLedger(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	today := time.Now().UTC()
	for _, model := range []string{"m1", "m2", "m3", "m4", "m5", "m6"} {
		seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", today, "eng", model, 10, 100)
	}
	seedTaskRunAnalyticsUsage(t, db, "other-tenant-id", today, "eng", "m1", 1000, 100)
	if _, err := db.Exec(`UPDATE usage_daily SET approx_cost_usd=cost_usd/2`); err != nil {
		t.Fatal(err)
	}
	var response taskRunAnalyticsCostsResponse
	decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?scope=ledger&groupBy=model", "test-token"), &response)
	if response.ApproximateCostUsd != 30 || response.Today.ApproximateCostUsd != 30 || response.Week.ApproximateCostUsd != 30 || response.Month.ApproximateCostUsd != 30 {
		t.Fatalf("approximate totals = %+v", response)
	}
	last := response.DailySeries[len(response.DailySeries)-1]
	if last.CostUsd != 60 || last.ApproximateCostUsd != 30 {
		t.Fatalf("daily total = %+v", last)
	}
	var modelApprox float64
	if len(response.SeriesByModel) != 5 {
		t.Fatalf("model series = %d", len(response.SeriesByModel))
	}
	for _, series := range response.SeriesByModel {
		point := series.DailySeries[len(series.DailySeries)-1]
		want := 5.0
		if series.Model == "other" {
			want = 10
		}
		if point.ApproximateCostUsd != want {
			t.Fatalf("model %s approximate = %v, want %v", series.Model, point.ApproximateCostUsd, want)
		}
		modelApprox += point.ApproximateCostUsd
	}
	if modelApprox != response.ApproximateCostUsd {
		t.Fatalf("model total = %v", modelApprox)
	}
}

func insertTaskRunAnalyticsCostRun(t *testing.T, db *sql.DB, tenant, runID, workspace, model string, startedAt time.Time) {
	t.Helper()
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: runID, AttemptID: runID + "-attempt", ClawID: runID + "-claw", TenantID: tenant, OwnerType: taskRunOwnerFactory, Workspace: workspace, Factory: "factory", Model: model, StartedAt: startedAt.UnixMilli()})
}

func seedTaskRunAnalyticsProviderUsage(t *testing.T, db *sql.DB, tenant, runID, sessionKey, provider, model string, day time.Time, cost float64, tokens int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO task_run_usage(id, tenant_id, run_id, session_key, model, model_provider, committed_total_tokens, committed_cost_usd, usage_day, first_seen_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, "usage-"+runID+"-"+sessionKey, tenant, runID, sessionKey, model, provider, tokens, cost, day.UTC().Format("2006-01-02"), day.UnixMilli(), day.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	// The provider breakdown reads the per-model rows recordTaskRunUsage
	// writes beside the session row.
	_, err = db.Exec(`INSERT INTO task_run_usage_models(tenant_id, run_id, session_key, model_provider, model, total_tokens, cost_usd, updated_at) VALUES(?,?,?,?,?,?,?,?)`, tenant, runID, sessionKey, provider, model, tokens, cost, day.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
}

// markTaskRunAnalyticsUsageApproximate flags a seeded session's cost as
// approximate on the session row and its per-model rows.
func markTaskRunAnalyticsUsageApproximate(t *testing.T, db *sql.DB, sessionKey string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE task_run_usage SET cost_approximate=1 WHERE session_key=?`, sessionKey); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE task_run_usage_models SET approx_cost_usd=cost_usd WHERE session_key=?`, sessionKey); err != nil {
		t.Fatal(err)
	}
}

func decodeTaskRunAnalyticsCostsFields(t *testing.T, s *Server, path, token string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, path, token), &fields)
	return fields
}

func TestTaskRunAnalyticsCostsByProviderAndModel(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	for _, runID := range []string{"anthropic-1", "anthropic-2", "openai-1", "unreported-1"} {
		insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", runID, "eng", "", now)
	}
	// Two sessions of one run on the same model must count that run once.
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "anthropic-1", "s1", "anthropic", "claude-sonnet-4-6", now, 3, 30)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "anthropic-1", "s2", "anthropic", "claude-sonnet-4-6", now, 2, 20)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "anthropic-2", "s1", "anthropic", "claude-sonnet-4-6", now, 4, 40)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "openai-1", "s1", "openai", "gpt-5.5", now, 6, 60)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "unreported-1", "s1", "", "", now, 1, 10)

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []taskRunAnalyticsProviderCost{
		{Provider: "anthropic", CostUsd: 9, TotalTokens: 90, RunCount: 2},
		{Provider: "openai", CostUsd: 6, TotalTokens: 60, RunCount: 1},
		{Provider: "unknown", CostUsd: 1, TotalTokens: 10, RunCount: 1},
	}
	if !reflect.DeepEqual(response.ByProvider, wantProviders) {
		t.Fatalf("byProvider = %+v, want %+v", response.ByProvider, wantProviders)
	}
	wantModels := []taskRunAnalyticsProviderModelCost{
		{Provider: "anthropic", Model: "claude-sonnet-4-6", CostUsd: 9, TotalTokens: 90, RunCount: 2},
		{Provider: "openai", Model: "gpt-5.5", CostUsd: 6, TotalTokens: 60, RunCount: 1},
		{Provider: "unknown", Model: "unknown", CostUsd: 1, TotalTokens: 10, RunCount: 1},
	}
	if !reflect.DeepEqual(response.ByModel, wantModels) {
		t.Fatalf("byModel = %+v, want %+v", response.ByModel, wantModels)
	}
	var providerCost, seriesCost float64
	for _, item := range response.ByProvider {
		providerCost += item.CostUsd
	}
	for _, day := range response.DailySeries {
		seriesCost += day.CostUsd
	}
	if providerCost != seriesCost {
		t.Fatalf("byProvider cost %v != dailySeries cost %v", providerCost, seriesCost)
	}
}

func TestTaskRunAnalyticsCostsWithoutGroupByOmitsBreakdown(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Now().UTC()
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "run-1", "eng", "", now)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "run-1", "s1", "anthropic", "claude-sonnet-4-6", now, 5, 50)

	fields := decodeTaskRunAnalyticsCostsFields(t, s, "/api/analytics/costs", "test-token")
	for _, key := range []string{"byProvider", "byModel"} {
		if raw, ok := fields[key]; ok {
			t.Fatalf("%s present without groupBy: %s", key, raw)
		}
	}
	fields = decodeTaskRunAnalyticsCostsFields(t, s, "/api/analytics/costs?groupBy=model", "test-token")
	for _, key := range []string{"byProvider", "byModel"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("%s missing for groupBy=model: %v", key, fields)
		}
	}
}

func TestTaskRunAnalyticsCostsLedgerScopeOmitsProvider(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Now().UTC()
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "run-1", "eng", "", now)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "run-1", "s1", "anthropic", "claude-sonnet-4-6", now, 5, 50)
	seedTaskRunAnalyticsUsage(t, db, "test-tenant-id", now, "eng", "claude-sonnet-4-6", 12.5, 125)

	fields := decodeTaskRunAnalyticsCostsFields(t, s, "/api/analytics/costs?scope=ledger&groupBy=model", "test-token")
	for _, key := range []string{"byProvider", "byModel"} {
		if raw, ok := fields[key]; ok {
			t.Fatalf("%s present in ledger scope: %s", key, raw)
		}
	}
	var grouped, plain taskRunAnalyticsCostsResponse
	decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?scope=ledger&groupBy=model", "test-token"), &grouped)
	decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?scope=ledger", "test-token"), &plain)
	if grouped.Today.CostUsd != 12.5 || grouped.Today.TotalTokens != 125 {
		t.Fatalf("ledger today = %+v, want the usage_daily total", grouped.Today)
	}
	if !reflect.DeepEqual(grouped.Today, plain.Today) || !reflect.DeepEqual(grouped.Week, plain.Week) || !reflect.DeepEqual(grouped.Month, plain.Month) || !reflect.DeepEqual(grouped.DailySeries, plain.DailySeries) {
		t.Fatalf("groupBy=model changed ledger totals: grouped=%+v plain=%+v", grouped, plain)
	}
}

func TestTaskRunAnalyticsCostsByProviderApproximate(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "anthropic-run", "eng", "", now)
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "openai-run", "eng", "", now)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "anthropic-run", "approx", "anthropic", "claude-sonnet-4-6", now, 4, 40)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "anthropic-run", "exact", "anthropic", "claude-opus-4-6", now, 6, 60)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "openai-run", "exact", "openai", "gpt-5.5", now, 5, 50)
	markTaskRunAnalyticsUsageApproximate(t, db, "approx")

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []taskRunAnalyticsProviderCost{
		{Provider: "anthropic", CostUsd: 10, ApproximateCostUsd: 4, TotalTokens: 100, RunCount: 1},
		{Provider: "openai", CostUsd: 5, TotalTokens: 50, RunCount: 1},
	}
	if !reflect.DeepEqual(response.ByProvider, wantProviders) {
		t.Fatalf("byProvider = %+v, want %+v", response.ByProvider, wantProviders)
	}
	wantModels := []taskRunAnalyticsProviderModelCost{
		{Provider: "anthropic", Model: "claude-opus-4-6", CostUsd: 6, TotalTokens: 60, RunCount: 1},
		{Provider: "openai", Model: "gpt-5.5", CostUsd: 5, TotalTokens: 50, RunCount: 1},
		{Provider: "anthropic", Model: "claude-sonnet-4-6", CostUsd: 4, ApproximateCostUsd: 4, TotalTokens: 40, RunCount: 1},
	}
	if !reflect.DeepEqual(response.ByModel, wantModels) {
		t.Fatalf("byModel = %+v, want %+v", response.ByModel, wantModels)
	}
	if response.ApproximateCostUsd != 4 {
		t.Fatalf("response approximate = %v, want 4", response.ApproximateCostUsd)
	}
}

// Provider and model come from the VM, so each list keeps the 20 costliest
// rows and folds the rest into one "other" row whose runCount is the number of
// distinct runs among the folded rows, not the sum of their run counts.
func TestTaskRunAnalyticsCostsBreakdownFoldsTailIntoOther(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	for _, runID := range []string{"head", "head-2", "tail-1", "tail-2"} {
		insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", runID, "eng", "", now)
	}
	provider := func(i int) string { return fmt.Sprintf("p%02d", i) }
	model := func(i int) string { return fmt.Sprintf("model-%02d", i) }
	// p00 is split over two runs; p01..p19 cost 99..81 on run "head".
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "head", "s00", provider(0), model(0), now, 50, 1)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "head-2", "s00", provider(0), model(0), now, 50, 1)
	for i := 1; i < 20; i++ {
		seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "head", fmt.Sprintf("s%02d", i), provider(i), model(i), now, float64(100-i), 1)
	}
	// Folded tail: p20 (10) shares run "head"; p21 (9) and p22 (4+4) span
	// runs "tail-1" and "tail-2". Distinct tail runs = 3; summed run counts = 4.
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "head", "s20", provider(20), model(20), now, 10, 1)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "tail-1", "s21", provider(21), model(21), now, 9, 1)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "tail-1", "s22", provider(22), model(22), now, 4, 1)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "tail-2", "s22", provider(22), model(22), now, 4, 1)
	markTaskRunAnalyticsUsageApproximate(t, db, "s21")

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(response.ByProvider) != 21 || len(response.ByModel) != 21 {
		t.Fatalf("breakdown lengths = %d/%d, want 20 rows plus other", len(response.ByProvider), len(response.ByModel))
	}
	for i := range 20 {
		wantRuns := 1
		if i == 0 {
			wantRuns = 2
		}
		wantProvider := taskRunAnalyticsProviderCost{Provider: provider(i), CostUsd: float64(100 - i), TotalTokens: 1, RunCount: wantRuns}
		wantModel := taskRunAnalyticsProviderModelCost{Provider: provider(i), Model: model(i), CostUsd: float64(100 - i), TotalTokens: 1, RunCount: wantRuns}
		if i == 0 {
			wantProvider.TotalTokens, wantModel.TotalTokens = 2, 2
		}
		if response.ByProvider[i] != wantProvider || response.ByModel[i] != wantModel {
			t.Fatalf("row %d = %+v / %+v, want %+v / %+v", i, response.ByProvider[i], response.ByModel[i], wantProvider, wantModel)
		}
	}
	wantOtherProvider := taskRunAnalyticsProviderCost{Provider: "other", CostUsd: 27, ApproximateCostUsd: 9, TotalTokens: 4, RunCount: 3}
	if got := response.ByProvider[20]; got != wantOtherProvider {
		t.Fatalf("other provider = %+v, want %+v", got, wantOtherProvider)
	}
	wantOtherModel := taskRunAnalyticsProviderModelCost{Provider: "other", Model: "other", CostUsd: 27, ApproximateCostUsd: 9, TotalTokens: 4, RunCount: 3}
	if got := response.ByModel[20]; got != wantOtherModel {
		t.Fatalf("other model = %+v, want %+v", got, wantOtherModel)
	}
	var providerCost, seriesCost float64
	for _, item := range response.ByProvider {
		providerCost += item.CostUsd
	}
	for _, day := range response.DailySeries {
		seriesCost += day.CostUsd
	}
	if math.Abs(providerCost-seriesCost) > 1e-9 {
		t.Fatalf("byProvider cost %v != dailySeries cost %v", providerCost, seriesCost)
	}
}

func TestTaskRunAnalyticsCostsBreakdownTenantIsolation(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Now().UTC()
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "tenant-a-1", "eng", "", now)
	insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", "tenant-a-2", "eng", "", now)
	insertTaskRunAnalyticsCostRun(t, db, "other-tenant-id", "tenant-b-1", "eng", "", now)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "tenant-a-1", "s1", "anthropic", "claude-sonnet-4-6", now, 3, 30)
	seedTaskRunAnalyticsProviderUsage(t, db, "test-tenant-id", "tenant-a-2", "s1", "anthropic", "claude-sonnet-4-6", now, 2, 20)
	seedTaskRunAnalyticsProviderUsage(t, db, "other-tenant-id", "tenant-b-1", "s1", "openai", "gpt-5.5", now, 7, 70)

	for _, tc := range []struct {
		token         string
		wantProviders []taskRunAnalyticsProviderCost
		wantModels    []taskRunAnalyticsProviderModelCost
	}{
		{
			token:         "test-token",
			wantProviders: []taskRunAnalyticsProviderCost{{Provider: "anthropic", CostUsd: 5, TotalTokens: 50, RunCount: 2}},
			wantModels:    []taskRunAnalyticsProviderModelCost{{Provider: "anthropic", Model: "claude-sonnet-4-6", CostUsd: 5, TotalTokens: 50, RunCount: 2}},
		},
		{
			token:         "other-token",
			wantProviders: []taskRunAnalyticsProviderCost{{Provider: "openai", CostUsd: 7, TotalTokens: 70, RunCount: 1}},
			wantModels:    []taskRunAnalyticsProviderModelCost{{Provider: "openai", Model: "gpt-5.5", CostUsd: 7, TotalTokens: 70, RunCount: 1}},
		},
	} {
		var response taskRunAnalyticsCostsResponse
		decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/costs?groupBy=model", tc.token), &response)
		if !reflect.DeepEqual(response.ByProvider, tc.wantProviders) || !reflect.DeepEqual(response.ByModel, tc.wantModels) {
			t.Fatalf("%s breakdown = %+v / %+v, want %+v / %+v", tc.token, response.ByProvider, response.ByModel, tc.wantProviders, tc.wantModels)
		}
	}
}

// T-B5.10: the costs breakdown reads the per-model usage the heartbeats
// recorded, so a run whose session switched models shows under each provider
// and model it ran on with that model's own tokens and cost.
func TestTaskRunAnalyticsCostsByModelReadsUsageModels(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	now := time.Now().UTC()
	record := func(runID string, snaps ...taskRunUsageSnapshot) {
		t.Helper()
		insertTaskRunAnalyticsCostRun(t, db, "test-tenant-id", runID, "eng", "", now)
		clawID := runID + "-claw"
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,template,status,task_run_id,created_at) VALUES(?,?,?,?,?,?,?)`, clawID, "test-tenant-id", clawID, "base", "connected", runID, now); err != nil {
			t.Fatal(err)
		}
		for _, snap := range snaps {
			if err := s.recordTaskRunUsage(clawID, snap); err != nil {
				t.Fatal(err)
			}
		}
	}
	record("mixed-run",
		providerSnapshot("s1", 1000, 400, "anthropic", "claude-sonnet-4-6", ptr(0.05)),
		providerSnapshot("s1", 2000, 500, "openai", "gpt-5.5", ptr(0.03)),
		providerSnapshot("s1", 3000, 600, "anthropic", "claude-haiku-4-5", ptr(0.02)),
	)
	record("openai-run", providerSnapshot("s1", 100, 50, "openai", "gpt-5.5", ptr(0.01)))

	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "test-tenant-id"}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []taskRunAnalyticsProviderCost{
		{Provider: "anthropic", CostUsd: 0.07, TotalTokens: 1400 + 3600, RunCount: 1},
		{Provider: "openai", CostUsd: 0.04, TotalTokens: 2500 + 150, RunCount: 2},
	}
	if len(response.ByProvider) != len(wantProviders) {
		t.Fatalf("byProvider = %+v, want %+v", response.ByProvider, wantProviders)
	}
	for i, want := range wantProviders {
		got := response.ByProvider[i]
		if got.Provider != want.Provider || got.TotalTokens != want.TotalTokens || got.RunCount != want.RunCount || math.Abs(got.CostUsd-want.CostUsd) > 1e-9 || got.ApproximateCostUsd != 0 {
			t.Fatalf("byProvider = %+v, want %+v", response.ByProvider, wantProviders)
		}
	}
	wantModels := []taskRunAnalyticsProviderModelCost{
		{Provider: "anthropic", Model: "claude-sonnet-4-6", CostUsd: 0.05, TotalTokens: 1400, RunCount: 1},
		{Provider: "openai", Model: "gpt-5.5", CostUsd: 0.04, TotalTokens: 2650, RunCount: 2},
		{Provider: "anthropic", Model: "claude-haiku-4-5", CostUsd: 0.02, TotalTokens: 3600, RunCount: 1},
	}
	if len(response.ByModel) != len(wantModels) {
		t.Fatalf("byModel = %+v, want %+v", response.ByModel, wantModels)
	}
	for i, want := range wantModels {
		got := response.ByModel[i]
		if got.Provider != want.Provider || got.Model != want.Model || got.TotalTokens != want.TotalTokens || got.RunCount != want.RunCount || math.Abs(got.CostUsd-want.CostUsd) > 1e-9 {
			t.Fatalf("byModel = %+v, want %+v", response.ByModel, wantModels)
		}
	}

	// Same shape on the wire as before the source moved.
	fields := decodeTaskRunAnalyticsCostsFields(t, s, "/api/analytics/costs?groupBy=model", "test-token")
	var byModel []map[string]json.RawMessage
	if err := json.Unmarshal(fields["byModel"], &byModel); err != nil {
		t.Fatalf("decode byModel %s: %v", fields["byModel"], err)
	}
	if len(byModel) != len(wantModels) {
		t.Fatalf("API byModel = %s, want %d rows", fields["byModel"], len(wantModels))
	}
	for _, row := range byModel {
		for key := range row {
			switch key {
			case "provider", "model", "costUsd", "approximateCostUsd", "totalTokens", "runCount":
			default:
				t.Fatalf("API byModel row has unexpected field %q: %s", key, fields["byModel"])
			}
		}
	}
	if _, ok := fields["byProvider"]; !ok {
		t.Fatalf("API response lost byProvider: %v", fields)
	}
}
