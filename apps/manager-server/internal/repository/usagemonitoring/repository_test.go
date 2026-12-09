package usagemonitoring_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	monitoringrepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagemonitoring"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

const testDayMS = int64(24 * time.Hour / time.Millisecond)

func TestMigrationCreatesUsageMonitoringRollupSchema(t *testing.T) {
	sqlDB, _ := newMonitoringRepositoryStore(t)
	for _, table := range []string{
		"usage_monitoring_account_daily_rollups_v1",
		"usage_monitoring_api_key_daily_rollups_v1",
		"usage_monitoring_selector_daily_rollups_v1",
		"usage_monitoring_event_projection_v1",
		"usage_monitoring_event_search_v1",
		"usage_monitoring_header_latest_v1",
		"usage_monitoring_rollup_state",
		"usage_monitoring_search_index_state",
	} {
		var count int
		if err := sqlDB.QueryRow(`select count(*) from sqlite_master where type = 'table' and name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("query table %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("table %s count = %d, want 1", table, count)
		}
	}
	for _, name := range []string{monitoringrepo.StatsRollupName, monitoringrepo.MetadataRollupName, monitoringrepo.ProjectionRollupName} {
		var version int
		var status string
		if err := sqlDB.QueryRow(`select schema_version, status from usage_monitoring_rollup_state where rollup_name = ?`, name).Scan(&version, &status); err != nil {
			t.Fatalf("query state %s: %v", name, err)
		}
		if version != monitoringrepo.SchemaVersion || status != "ready" {
			t.Fatalf("state %s = version:%d status:%q", name, version, status)
		}
	}
}

func TestUsageMonitoringSearchIndexTracksProjectionInsertUpdateAndDelete(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	fromMS := int64(1_800_057_600_000)
	toMS := fromMS + testDayMS
	event := monitoringRepositoryEvent(
		"search-index-event",
		fromMS+1_000,
		"gpt-search",
		"key-search",
		"search@example.com",
		"auth-search",
		"source-search",
		false,
		10,
		2,
		0,
	)
	event.RequestID = "initial-marker"
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert search event: %v", err)
	}
	var eventID int64
	if err := sqlDB.QueryRowContext(ctx, `select id from usage_events where event_hash = ?`, event.EventHash).Scan(&eventID); err != nil {
		t.Fatalf("read search event id: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	countSearchEvents := func(query string) int64 {
		t.Helper()
		count, _, available, err := db.UsageMonitoringEventsCount(ctx, store.AnalyticsFilter{
			FromMS:        fromMS,
			ToMS:          toMS,
			SearchQuery:   query,
			IncludeFailed: true,
		})
		if err != nil || !available {
			t.Fatalf("search count query %q: available=%v err=%v", query, available, err)
		}
		return count
	}
	if got := countSearchEvents("initial-marker"); got != 1 {
		t.Fatalf("initial search count = %d, want 1", got)
	}

	if _, err := sqlDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1
		set search_text = 'updated-marker' where event_id = ?`, eventID); err != nil {
		t.Fatalf("update event projection search text: %v", err)
	}
	if got := countSearchEvents("initial-marker"); got != 0 {
		t.Fatalf("stale search count = %d, want 0", got)
	}
	if got := countSearchEvents("updated-marker"); got != 1 {
		t.Fatalf("updated search count = %d, want 1", got)
	}

	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1 where event_id = ?`, eventID); err != nil {
		t.Fatalf("delete event projection: %v", err)
	}
	if got := countSearchEvents("updated-marker"); got != 0 {
		t.Fatalf("deleted search count = %d, want 0", got)
	}
}

func TestSuccessfulResponseHeadersDoNotEnterFailureSearchStorage(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	marker := strings.Repeat("unindexed-success-header-marker-", 128)
	payload, err := json.Marshal(map[string]any{
		"timestamp": "2026-04-25T00:00:00Z",
		"failed":    false,
		"provider":  "openai",
		"model":     "gpt-5.4",
		"endpoint":  "POST /v1/chat/completions",
		"tokens":    map[string]any{"input_tokens": 1, "total_tokens": 1},
		"response_headers": map[string]any{
			"Content-Type":                 []any{"application/json"},
			"X-CPAMP-Unindexed-Diagnostic": []any{marker},
		},
	})
	if err != nil {
		t.Fatalf("marshal successful event: %v", err)
	}
	event, err := usage.NormalizeRaw(payload)
	if err != nil {
		t.Fatalf("normalize successful event: %v", err)
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert successful event: %v", err)
	}

	var eventID int64
	var failBody, failSummary, metadataJSON, rawJSON string
	if err := sqlDB.QueryRowContext(ctx, `select id, coalesce(fail_body, ''), coalesce(fail_summary, ''),
		coalesce(response_metadata_json, ''), coalesce(raw_json, '')
		from usage_events where event_hash = ?`, event.EventHash).Scan(&eventID, &failBody, &failSummary, &metadataJSON, &rawJSON); err != nil {
		t.Fatalf("read persisted successful event: %v", err)
	}
	if failBody != "" || failSummary != "" {
		t.Fatalf("persisted failure fields = body:%q summary:%q", failBody, failSummary)
	}
	if !strings.Contains(metadataJSON, "application/json") || !strings.Contains(rawJSON, marker) {
		t.Fatalf("persisted metadata/raw json missing: metadata=%q rawHasMarker=%v", metadataJSON, strings.Contains(rawJSON, marker))
	}

	catchUpMonitoringRepository(t, ctx, db)
	var searchText string
	if err := sqlDB.QueryRowContext(ctx, `select search_text from usage_monitoring_event_projection_v1 where event_id = ?`, eventID).Scan(&searchText); err != nil {
		t.Fatalf("read successful event projection: %v", err)
	}
	if strings.Contains(searchText, marker) {
		t.Fatalf("projection search text contains response header marker")
	}
	assertSearchIndexCount(t, ctx, sqlDB, marker, 0)
}

func TestMigrationBackfillsSearchIndexForExistingProjection(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	fromMS := int64(1_800_057_600_000)
	event := monitoringRepositoryEvent(
		"search-index-upgrade",
		fromMS+1_000,
		"gpt-search",
		"key-search",
		"upgrade@example.com",
		"auth-search",
		"source-search",
		false,
		10,
		2,
		0,
	)
	event.RequestID = "upgrade-marker"
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert upgrade search event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_event_search_v1`); err != nil {
		t.Fatalf("drop search index fixture: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_search_index_state`); err != nil {
		t.Fatalf("drop search index state fixture: %v", err)
	}
	if err := sqliterepo.Migrate(sqlDB); err != nil {
		t.Fatalf("migrate existing projection search index: %v", err)
	}

	count, _, available, err := db.UsageMonitoringEventsCount(ctx, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          fromMS + testDayMS,
		SearchQuery:   "upgrade-marker",
		IncludeFailed: true,
	})
	if err != nil || !available || count != 1 {
		t.Fatalf("backfilled search count = %d, available=%v err=%v", count, available, err)
	}
}

func TestMigrationRebuildsSearchIndexWhenReadyStateSurvivesMissingIndex(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	fromMS := int64(1_800_057_600_000)
	event := monitoringRepositoryEvent(
		"search-index-recovery",
		fromMS+1_000,
		"gpt-search",
		"key-search",
		"recovery@example.com",
		"auth-search",
		"source-search",
		false,
		10,
		2,
		0,
	)
	event.RequestID = "recovery-marker"
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert recovery search event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_event_search_v1`); err != nil {
		t.Fatalf("drop search index fixture: %v", err)
	}
	var ready int
	if err := sqlDB.QueryRowContext(ctx, `select ready from usage_monitoring_search_index_state where id = 1`).Scan(&ready); err != nil {
		t.Fatalf("read surviving search index state: %v", err)
	}
	if ready != 1 {
		t.Fatalf("surviving search index ready = %d, want 1", ready)
	}
	if err := sqliterepo.Migrate(sqlDB); err != nil {
		t.Fatalf("migrate recreated projection search index: %v", err)
	}

	count, _, available, err := db.UsageMonitoringEventsCount(ctx, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          fromMS + testDayMS,
		SearchQuery:   "recovery-marker",
		IncludeFailed: true,
	})
	if err != nil || !available || count != 1 {
		t.Fatalf("recovered search count = %d, available=%v err=%v", count, available, err)
	}
}

func TestMigrationRecoversMissingStatsTableAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, db := openMonitoringRepositoryStore(t, path)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("stats-recovery-a", baseMS+1_000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 10, 5, 10),
		monitoringRepositoryEvent("stats-recovery-b", baseMS+2_000, "gpt-b", "key-b", "bob@example.com", "auth-b", "source-b", true, 20, 7, 20),
	}); err != nil {
		t.Fatalf("insert stats recovery events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)
	filter := store.AnalyticsFilter{FromMS: baseMS, ToMS: baseMS + testDayMS, IncludeFailed: true}
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)

	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_api_key_daily_rollups_v1`); err != nil {
		t.Fatalf("drop API key stats table: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close damaged stats database: %v", err)
	}
	sqlDB, db = openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = sqlDB.Close() })

	state, err := db.UsageMonitoringState(ctx, monitoringrepo.StatsRollupName)
	if err != nil {
		t.Fatalf("load recovered stats state: %v", err)
	}
	if state.Status != "pending" || state.CoverageEventID != 0 || state.ProcessedEvents != 0 || state.TargetEventID == 0 {
		t.Fatalf("recovered stats state = %#v", state)
	}
	var accountRows int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from usage_monitoring_account_daily_rollups_v1`).Scan(&accountRows); err != nil {
		t.Fatalf("count reset account stats rows: %v", err)
	}
	if accountRows != 0 {
		t.Fatalf("surviving account stats rows = %d, want 0", accountRows)
	}

	catchUpMonitoringRepository(t, ctx, db)
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
}

func TestMigrationRecoversMissingMetadataTableAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, db := openMonitoringRepositoryStore(t, path)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("metadata-recovery", baseMS+1_000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 10, 5, 10),
	}); err != nil {
		t.Fatalf("insert metadata recovery event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_header_latest_v1`); err != nil {
		t.Fatalf("drop header metadata table: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close damaged metadata database: %v", err)
	}
	sqlDB, db = openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = sqlDB.Close() })

	state, err := db.UsageMonitoringState(ctx, monitoringrepo.MetadataRollupName)
	if err != nil {
		t.Fatalf("load recovered metadata state: %v", err)
	}
	if state.Status != "pending" || state.CoverageEventID != 0 || state.ProcessedEvents != 0 || state.TargetEventID == 0 {
		t.Fatalf("recovered metadata state = %#v", state)
	}
	var selectorRows int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from usage_monitoring_selector_daily_rollups_v1`).Scan(&selectorRows); err != nil {
		t.Fatalf("count reset selector rows: %v", err)
	}
	if selectorRows != 0 {
		t.Fatalf("surviving selector rows = %d, want 0", selectorRows)
	}

	catchUpMonitoringRepository(t, ctx, db)
	filter := store.AnalyticsFilter{FromMS: baseMS, ToMS: baseMS + testDayMS, IncludeFailed: true}
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
	assertHeaderReadersMatchRaw(t, ctx, db, baseMS, 10)
}

func TestMigrationRecoversMissingProjectionAndClearsStaleSearchIndexAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, db := openMonitoringRepositoryStore(t, path)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	event := monitoringRepositoryEvent("projection-recovery", baseMS+1_000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 10, 5, 10)
	event.RequestID = "freshprojectionmarker"
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert projection recovery event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)
	if _, err := sqlDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set search_text = 'staleprojectionmarker'`); err != nil {
		t.Fatalf("seed stale projection search text: %v", err)
	}
	assertSearchIndexCount(t, ctx, sqlDB, "staleprojectionmarker", 1)

	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_event_projection_v1`); err != nil {
		t.Fatalf("drop event projection table: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close damaged projection database: %v", err)
	}
	sqlDB, db = openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = sqlDB.Close() })

	state, err := db.UsageMonitoringState(ctx, monitoringrepo.ProjectionRollupName)
	if err != nil {
		t.Fatalf("load recovered projection state: %v", err)
	}
	if state.Status != "pending" || state.CoverageEventID != 0 || state.ProcessedEvents != 0 || state.TargetEventID == 0 {
		t.Fatalf("recovered projection state = %#v", state)
	}
	assertSearchIndexCount(t, ctx, sqlDB, "staleprojectionmarker", 0)

	catchUpMonitoringRepository(t, ctx, db)
	filter := store.AnalyticsFilter{FromMS: baseMS, ToMS: baseMS + testDayMS, IncludeFailed: true}
	assertProjectionCoreReadersMatchRaw(t, ctx, db, filter)
	assertSearchIndexCount(t, ctx, sqlDB, "freshprojectionmarker", 1)
}

func TestMigrationRecoversMissingStatsStateWithoutDoubleCounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, db := openMonitoringRepositoryStore(t, path)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("stats-state-recovery", baseMS+1_000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 10, 5, 10),
	}); err != nil {
		t.Fatalf("insert stats state recovery event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_rollup_state where rollup_name = ?`, monitoringrepo.StatsRollupName); err != nil {
		t.Fatalf("delete stats rollup state: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close missing-state database: %v", err)
	}
	sqlDB, db = openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = sqlDB.Close() })

	catchUpMonitoringRepository(t, ctx, db)
	filter := store.AnalyticsFilter{FromMS: baseMS, ToMS: baseMS + testDayMS, IncludeFailed: true}
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
}

func TestUsageMonitoringRollupsMatchRawAcrossEdgesTailAndOutOfOrderTimestamps(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	day0 := int64(1_800_057_600_000)
	fromMS := day0 + 6*60*60*1000
	toMS := day0 + 4*testDayMS + 18*60*60*1000
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"gpt-a": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
			},
		},
		"gpt-b": {Prompt: 3, Completion: 4},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}

	initial := []usage.Event{
		monitoringRepositoryEvent("edge-left", day0+8*60*60*1000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 150, 30, 12),
		monitoringRepositoryEvent("day-one", day0+testDayMS+2*60*60*1000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", true, 280_000, 40, 25),
		monitoringRepositoryEvent("day-two", day0+2*testDayMS+3*60*60*1000, "gpt-b", "key-b", "bob@example.com", "auth-b", "source-b", false, 90, 20, 0),
		monitoringRepositoryEvent("day-three", day0+3*testDayMS+4*60*60*1000, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 80, 10, 35),
		monitoringRepositoryEvent("edge-right", day0+4*testDayMS+10*60*60*1000, "gpt-b", "key-b", "bob@example.com", "auth-b", "source-b", false, 70, 15, 45),
		monitoringRepositoryEvent("zero-token", day0+2*testDayMS+4*60*60*1000, "gpt-b", "key-b", "bob@example.com", "auth-b", "source-b", false, 0, 0, 15),
	}
	initial[0].ReasoningTokens = 7
	if _, err := db.InsertEvents(ctx, initial); err != nil {
		t.Fatalf("insert initial events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	assertMonitoringReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		IncludeFailed: true,
	})
	assertProjectionCoreReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		IncludeFailed: true,
	})
	assertMonitoringReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Models:        []string{"gpt-a"},
		Providers:     []string{"codex"},
		Accounts:      []string{"alice@example.com"},
		APIKeyHashes:  []string{"key-a"},
		RequestTypes:  []string{"codex"},
		IncludeFailed: false,
	})
	assertProjectionCoreReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		SearchQuery:   "alice",
		IncludeFailed: true,
	})

	olderHeaderTail := monitoringRepositoryEvent(
		"tail-older-header",
		day0+testDayMS+60*60*1000,
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-z",
		false,
		110,
		22,
		18,
	)
	newerHeaderTail := monitoringRepositoryEvent(
		"tail-newer-header",
		day0+2*testDayMS+12*60*60*1000,
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-z",
		false,
		120,
		24,
		20,
	)
	if _, err := db.InsertEvents(ctx, []usage.Event{olderHeaderTail, newerHeaderTail}); err != nil {
		t.Fatalf("insert pending tail: %v", err)
	}

	filter := store.AnalyticsFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
	assertProjectionCoreReadersMatchRaw(t, ctx, db, filter)
	assertHeaderReadersMatchRaw(t, ctx, db, fromMS, 100)

	catchUpMonitoringRepository(t, ctx, db)
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
	assertProjectionCoreReadersMatchRaw(t, ctx, db, filter)
	assertHeaderReadersMatchRaw(t, ctx, db, fromMS, 100)

	statsBefore, err := db.UsageMonitoringState(ctx, monitoringrepo.StatsRollupName)
	if err != nil {
		t.Fatalf("stats state before idempotent catch-up: %v", err)
	}
	metadataBefore, err := db.UsageMonitoringState(ctx, monitoringrepo.MetadataRollupName)
	if err != nil {
		t.Fatalf("metadata state before idempotent catch-up: %v", err)
	}
	statsResult, err := db.CatchUpUsageMonitoringStats(ctx, 1000, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("idempotent stats catch-up: %v", err)
	}
	metadataResult, err := db.CatchUpUsageMonitoringMetadata(ctx, 1000, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("idempotent metadata catch-up: %v", err)
	}
	if statsResult.Processed != 0 || metadataResult.Processed != 0 {
		t.Fatalf("idempotent catch-up processed stats:%d metadata:%d", statsResult.Processed, metadataResult.Processed)
	}
	statsAfter, _ := db.UsageMonitoringState(ctx, monitoringrepo.StatsRollupName)
	metadataAfter, _ := db.UsageMonitoringState(ctx, monitoringrepo.MetadataRollupName)
	if statsAfter.CoverageEventID != statsBefore.CoverageEventID || metadataAfter.CoverageEventID != metadataBefore.CoverageEventID {
		t.Fatalf("idempotent coverage changed stats:%#v metadata:%#v", statsAfter, metadataAfter)
	}
}

func TestUsageMonitoringStatsRevisionMismatchUsesEventProjectionUntilRebuilt(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{"gpt-a": {Prompt: 1}}); err != nil {
		t.Fatalf("save initial prices: %v", err)
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("revision", baseMS+testDayMS, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 150, 10, 10),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"gpt-a": {Prompt: 1, ContextTiers: []store.ModelPriceContextTier{{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true}}},
	}); err != nil {
		t.Fatalf("change price structure: %v", err)
	}
	filter := store.AnalyticsFilter{FromMS: baseMS, ToMS: baseMS + 3*testDayMS, IncludeFailed: true}
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
	catchUpMonitoringRepository(t, ctx, db)
	assertMonitoringReadersMatchRaw(t, ctx, db, filter)
}

func TestUsageMonitoringStatsFailureDoesNotAdvanceCheckpoint(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("before-failure", baseMS+testDayMS, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 10, 5, 10),
	}); err != nil {
		t.Fatalf("insert initial event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)
	before, err := db.UsageMonitoringState(ctx, monitoringrepo.StatsRollupName)
	if err != nil {
		t.Fatalf("state before failure: %v", err)
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{
		monitoringRepositoryEvent("during-failure", baseMS+2*testDayMS, "gpt-a", "key-a", "alice@example.com", "auth-a", "source-a", false, 20, 5, 10),
	}); err != nil {
		t.Fatalf("insert pending event: %v", err)
	}
	if _, err := sqlDB.Exec(`drop table usage_monitoring_api_key_daily_rollups_v1`); err != nil {
		t.Fatalf("drop api key rollup table: %v", err)
	}
	if _, err := db.CatchUpUsageMonitoringStats(ctx, 1000, time.Now().UnixMilli()); err == nil {
		t.Fatal("catch-up unexpectedly succeeded after dropping rollup table")
	}
	after, err := db.UsageMonitoringState(ctx, monitoringrepo.StatsRollupName)
	if err != nil {
		t.Fatalf("state after failure: %v", err)
	}
	if after.CoverageEventID != before.CoverageEventID || after.ProcessedEvents != before.ProcessedEvents {
		t.Fatalf("checkpoint advanced after failed batch: before=%#v after=%#v", before, after)
	}
}

func TestUsageMonitoringProjectionSearchMatchesRawAndPreservesWildcardFallback(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	first := monitoringRepositoryEvent(
		"beta",
		baseMS+testDayMS,
		"model-qx",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-a",
		false,
		10,
		5,
		10,
	)
	first.RequestID = "alpha"
	second := monitoringRepositoryEvent(
		"search-second",
		baseMS+testDayMS+1_000,
		"model-other",
		"key-b",
		"bob@example.com",
		"auth-b",
		"source-b",
		false,
		20,
		5,
		20,
	)
	if _, err := db.InsertEvents(ctx, []usage.Event{first, second}); err != nil {
		t.Fatalf("insert search events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	for _, query := range []string{"q", "qx", "ALPHA", "alphabeta"} {
		t.Run("query-"+query, func(t *testing.T) {
			assertProjectionCoreReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
				FromMS:        baseMS,
				ToMS:          baseMS + 3*testDayMS,
				SearchQuery:   query,
				IncludeFailed: true,
			})
		})
	}

	for _, query := range []string{"%", "_", "alpha%beta", "alpha_beta"} {
		t.Run("wildcard-"+query, func(t *testing.T) {
			filter := store.AnalyticsFilter{
				FromMS:        baseMS,
				ToMS:          baseMS + 3*testDayMS,
				SearchQuery:   query,
				IncludeFailed: true,
			}
			if _, err := db.EventsCountWithFilter(ctx, filter); err != nil {
				t.Fatalf("raw wildcard count: %v", err)
			}
			if _, _, available, err := db.UsageMonitoringEventsCount(ctx, filter); err != nil {
				t.Fatalf("projection wildcard count: %v", err)
			} else if available {
				t.Fatal("projection accepted a LIKE wildcard search that requires raw per-field semantics")
			}
			if _, _, available, err := db.UsageMonitoringFilterOptions(ctx, filter); err != nil {
				t.Fatalf("projection wildcard filter options: %v", err)
			} else if available {
				t.Fatal("filter option projection accepted a LIKE wildcard search that requires raw per-field semantics")
			}
		})
	}
}

func TestUsageMonitoringProjectionTailKeysetMatchesRawWithOutOfOrderTimestamps(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	initialOffsets := []int64{5_000, 1_000, 5_000, 3_000}
	initial := make([]usage.Event, 0, len(initialOffsets))
	for index, offset := range initialOffsets {
		initial = append(initial, monitoringRepositoryEvent(
			fmt.Sprintf("initial-%d", index),
			baseMS+offset,
			"gpt-a",
			"key-a",
			"alice@example.com",
			"auth-a",
			"source-a",
			false,
			10,
			5,
			10,
		))
	}
	if _, err := db.InsertEvents(ctx, initial); err != nil {
		t.Fatalf("insert initial events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	tailOffsets := []int64{2_000, 6_000, 5_000}
	tail := make([]usage.Event, 0, len(tailOffsets))
	for index, offset := range tailOffsets {
		tail = append(tail, monitoringRepositoryEvent(
			fmt.Sprintf("tail-%d", index),
			baseMS+offset,
			"gpt-a",
			"key-a",
			"alice@example.com",
			"auth-a",
			"source-a",
			false,
			10,
			5,
			10,
		))
	}
	if _, err := db.InsertEvents(ctx, tail); err != nil {
		t.Fatalf("insert tail events: %v", err)
	}

	filter := store.AnalyticsFilter{
		FromMS:        baseMS,
		ToMS:          baseMS + testDayMS,
		IncludeFailed: true,
	}
	assertProjectionPagesMatchRaw(t, ctx, db, filter, 2, len(initial)+len(tail))
	catchUpMonitoringRepository(t, ctx, db)
	assertProjectionPagesMatchRaw(t, ctx, db, filter, 2, len(initial)+len(tail))
}

func TestUsageMonitoringMetadataBackfillRefreshesHistoricalHeadersWithoutReset(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := sqlDB.ExecContext(ctx, `insert into usage_events (
		event_hash, timestamp_ms, timestamp, provider, model, auth_index,
		source, source_hash, account_snapshot, auth_file_snapshot,
		auth_provider_snapshot, failed, header_quota_plan_type, raw_json,
		created_at_ms
	) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"metadata-backfill",
		baseMS+testDayMS,
		time.UnixMilli(baseMS+testDayMS).UTC().Format(time.RFC3339Nano),
		"codex",
		"gpt-a",
		"auth-a",
		"source-a",
		"hash-auth-a",
		"alice@example.com",
		"auth-a.json",
		"codex",
		0,
		"legacy",
		`{"response_headers":{"X-Codex-Plan-Type":["plus"],"X-OAI-Request-ID":["backfilled-trace"]}}`,
		baseMS+testDayMS,
	); err != nil {
		t.Fatalf("insert legacy event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)
	items, _, available, err := db.UsageMonitoringHeaderSnapshots(ctx, baseMS, 10)
	if err != nil || !available {
		t.Fatalf("load initial headers: available=%v err=%v", available, err)
	}
	if len(items) != 1 || items[0].HeaderQuotaPlanType != "legacy" || items[0].HeaderTraceID != "" {
		t.Fatalf("initial headers = %#v", items)
	}
	stateBefore, err := db.UsageMonitoringState(ctx, monitoringrepo.MetadataRollupName)
	if err != nil {
		t.Fatalf("metadata state before backfill: %v", err)
	}
	updated, err := db.BackfillUsageResponseMetadata(ctx, 10)
	if err != nil || updated != 1 {
		t.Fatalf("backfill response metadata updated=%d err=%v", updated, err)
	}
	stateAfter, err := db.UsageMonitoringState(ctx, monitoringrepo.MetadataRollupName)
	if err != nil {
		t.Fatalf("metadata state after backfill: %v", err)
	}
	if stateAfter.CoverageEventID != stateBefore.CoverageEventID || stateAfter.ProcessedEvents != stateBefore.ProcessedEvents {
		t.Fatalf("metadata checkpoint changed during targeted refresh: before=%#v after=%#v", stateBefore, stateAfter)
	}
	items, _, available, err = db.UsageMonitoringHeaderSnapshots(ctx, baseMS, 10)
	if err != nil || !available {
		t.Fatalf("load rebuilt headers: available=%v err=%v", available, err)
	}
	if len(items) != 1 || items[0].HeaderTraceID != "backfilled-trace" || items[0].HeaderQuotaPlanType != "plus" {
		t.Fatalf("target-refreshed headers = %#v", items)
	}
	var searchText string
	if err := sqlDB.QueryRowContext(ctx, `select search_text from usage_monitoring_event_projection_v1 where event_id = ?`, items[0].ID).Scan(&searchText); err != nil {
		t.Fatalf("read refreshed event projection: %v", err)
	}
	if !strings.Contains(searchText, "backfilled-trace") {
		t.Fatalf("event projection search_text was not refreshed: %q", searchText)
	}
}

func TestUsageMonitoringMetadataBackfillRollsBackEventWhenProjectionRefreshFails(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	if _, err := sqlDB.ExecContext(ctx, `insert into usage_events (
		event_hash, timestamp_ms, timestamp, provider, model, auth_index,
		source, source_hash, account_snapshot, auth_file_snapshot,
		auth_provider_snapshot, failed, raw_json, created_at_ms
	) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"metadata-rollback",
		baseMS+testDayMS,
		time.UnixMilli(baseMS+testDayMS).UTC().Format(time.RFC3339Nano),
		"codex",
		"gpt-a",
		"auth-a",
		"source-a",
		"hash-auth-a",
		"alice@example.com",
		"auth-a.json",
		"codex",
		0,
		`{"response_headers":{"X-Codex-Plan-Type":["plus"],"X-OAI-Request-ID":["rollback-trace"]}}`,
		baseMS+testDayMS,
	); err != nil {
		t.Fatalf("insert legacy event: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `drop table usage_monitoring_event_projection_v1`); err != nil {
		t.Fatalf("drop event projection: %v", err)
	}
	updated, err := db.BackfillUsageResponseMetadata(ctx, 10)
	if err == nil || updated != 0 {
		t.Fatalf("backfill after projection failure updated=%d err=%v", updated, err)
	}
	var metadata sql.NullString
	var planType sql.NullString
	var traceID sql.NullString
	if err := sqlDB.QueryRowContext(ctx, `select response_metadata_json,
		header_quota_plan_type, header_trace_id from usage_events
		where event_hash = 'metadata-rollback'`).Scan(&metadata, &planType, &traceID); err != nil {
		t.Fatalf("read rolled back event: %v", err)
	}
	if metadata.Valid || planType.Valid || traceID.Valid {
		t.Fatalf("usage event was partially updated: metadata=%#v plan=%#v trace=%#v", metadata, planType, traceID)
	}
}

func TestUsageMonitoringMetadataBackfillOlderEventDoesNotReplaceLatestHeader(t *testing.T) {
	sqlDB, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	baseMS := int64(1_800_057_600_000)
	olderMS := baseMS + testDayMS
	if _, err := sqlDB.ExecContext(ctx, `insert into usage_events (
		event_hash, timestamp_ms, timestamp, provider, model, auth_index,
		source, source_hash, account_snapshot, auth_file_snapshot,
		auth_provider_snapshot, failed, header_quota_plan_type, raw_json,
		created_at_ms
	) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"metadata-older",
		olderMS,
		time.UnixMilli(olderMS).UTC().Format(time.RFC3339Nano),
		"codex",
		"gpt-a",
		"auth-a",
		"source-a",
		"hash-auth-a",
		"alice@example.com",
		"auth-a.json",
		"codex",
		0,
		"legacy",
		`{"response_headers":{"X-Codex-Plan-Type":["plus"],"X-OAI-Request-ID":["older-backfilled-trace"]}}`,
		olderMS,
	); err != nil {
		t.Fatalf("insert older legacy event: %v", err)
	}
	newer := monitoringRepositoryEvent(
		"metadata-newer",
		olderMS+10_000,
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-a",
		false,
		10,
		5,
		10,
	)
	newer.HeaderQuotaPlanType = "team"
	newer.HeaderTraceID = "newer-trace"
	if _, err := db.InsertEvents(ctx, []usage.Event{newer}); err != nil {
		t.Fatalf("insert newer event: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	updated, err := db.BackfillUsageResponseMetadata(ctx, 10)
	if err != nil || updated != 1 {
		t.Fatalf("backfill older metadata updated=%d err=%v", updated, err)
	}
	items, _, available, err := db.UsageMonitoringHeaderSnapshots(ctx, baseMS, 10)
	if err != nil || !available {
		t.Fatalf("load headers after older backfill: available=%v err=%v", available, err)
	}
	if len(items) != 1 || items[0].EventHash != "metadata-newer" ||
		items[0].HeaderQuotaPlanType != "team" || items[0].HeaderTraceID != "newer-trace" {
		t.Fatalf("older backfill replaced latest header: %#v", items)
	}
}

func assertMonitoringReadersMatchRaw(t *testing.T, ctx context.Context, db *store.Store, filter store.AnalyticsFilter) {
	t.Helper()
	rawAccounts, err := db.AccountModelStatsWithFilter(ctx, filter)
	if err != nil {
		t.Fatalf("raw account stats: %v", err)
	}
	rolledAccounts, _, available, err := db.UsageMonitoringAccountStats(ctx, filter)
	if err != nil {
		t.Fatalf("rollup account stats: %v", err)
	}
	if !available {
		t.Fatal("rollup account stats unavailable")
	}
	if !reflect.DeepEqual(rolledAccounts, rawAccounts) {
		t.Fatalf("account stats mismatch\nrollup=%#v\nraw=%#v", rolledAccounts, rawAccounts)
	}

	rawAPIKeys, err := db.APIKeyModelStatsWithFilter(ctx, filter)
	if err != nil {
		t.Fatalf("raw api key stats: %v", err)
	}
	rolledAPIKeys, _, available, err := db.UsageMonitoringAPIKeyStats(ctx, filter)
	if err != nil {
		t.Fatalf("rollup api key stats: %v", err)
	}
	if !available {
		t.Fatal("rollup api key stats unavailable")
	}
	if !reflect.DeepEqual(rolledAPIKeys, rawAPIKeys) {
		t.Fatalf("api key stats mismatch\nrollup=%#v\nraw=%#v", rolledAPIKeys, rawAPIKeys)
	}

	selectorFilter := store.AnalyticsFilter{FromMS: filter.FromMS, ToMS: filter.ToMS, IncludeFailed: true}
	rawSelectors, err := db.FilterSelectorValuesWithFilter(ctx, selectorFilter)
	if err != nil {
		t.Fatalf("raw selectors: %v", err)
	}
	rolledSelectors, _, available, err := db.UsageMonitoringFilterSelectors(ctx, selectorFilter)
	if err != nil {
		t.Fatalf("rollup selectors: %v", err)
	}
	if !available {
		t.Fatal("rollup selectors unavailable")
	}
	if !reflect.DeepEqual(rolledSelectors, rawSelectors) {
		t.Fatalf("selector mismatch\nrollup=%#v\nraw=%#v", rolledSelectors, rawSelectors)
	}
}

func assertProjectionCoreReadersMatchRaw(t *testing.T, ctx context.Context, db *store.Store, filter store.AnalyticsFilter) {
	t.Helper()
	rawAggregate, err := db.AggregateWithFilter(ctx, filter)
	if err != nil {
		t.Fatalf("raw aggregate: %v", err)
	}
	projectedAggregate, _, available, err := db.UsageMonitoringAggregate(ctx, filter)
	if err != nil {
		t.Fatalf("projected aggregate: %v", err)
	}
	if !available || !reflect.DeepEqual(projectedAggregate, rawAggregate) {
		t.Fatalf("aggregate mismatch available=%v\nprojection=%#v\nraw=%#v", available, projectedAggregate, rawAggregate)
	}

	rawModels, err := db.ModelStatsWithFilter(ctx, filter, 0)
	if err != nil {
		t.Fatalf("raw model stats: %v", err)
	}
	projectedModels, _, available, err := db.UsageMonitoringModelStats(ctx, filter)
	if err != nil {
		t.Fatalf("projected model stats: %v", err)
	}
	if !available || !reflect.DeepEqual(projectedModels, rawModels) {
		t.Fatalf("model stats mismatch available=%v\nprojection=%#v\nraw=%#v", available, projectedModels, rawModels)
	}

	rawCount, err := db.EventsCountWithFilter(ctx, filter)
	if err != nil {
		t.Fatalf("raw events count: %v", err)
	}
	projectedCount, _, available, err := db.UsageMonitoringEventsCount(ctx, filter)
	if err != nil {
		t.Fatalf("projected events count: %v", err)
	}
	if !available || projectedCount != rawCount {
		t.Fatalf("events count mismatch available=%v projection=%d raw=%d", available, projectedCount, rawCount)
	}

	rawPage, err := db.EventsPageWithFilter(ctx, filter, 0, 0, 3)
	if err != nil {
		t.Fatalf("raw events page: %v", err)
	}
	projectedPage, _, available, err := db.UsageMonitoringEventsPage(ctx, filter, 0, 0, 3)
	if err != nil {
		t.Fatalf("projected events page: %v", err)
	}
	if !available || !reflect.DeepEqual(projectedPage, rawPage) {
		t.Fatalf("events page mismatch available=%v\nprojection=%#v\nraw=%#v", available, projectedPage, rawPage)
	}

	rawFilterOptions, err := db.FilterOptionValuesWithFilter(ctx, filter)
	if err != nil {
		t.Fatalf("raw filter options: %v", err)
	}
	projectedFilterOptions, _, available, err := db.UsageMonitoringFilterOptions(ctx, filter)
	if err != nil {
		t.Fatalf("projected filter options: %v", err)
	}
	if !available || !reflect.DeepEqual(projectedFilterOptions, rawFilterOptions) {
		t.Fatalf("filter options mismatch available=%v\nprojection=%#v\nraw=%#v", available, projectedFilterOptions, rawFilterOptions)
	}
}

func assertProjectionPagesMatchRaw(
	t *testing.T,
	ctx context.Context,
	db *store.Store,
	filter store.AnalyticsFilter,
	limit int,
	wantItems int,
) {
	t.Helper()
	beforeMS := int64(0)
	beforeID := int64(0)
	seen := map[int64]struct{}{}
	for pageIndex := 0; ; pageIndex++ {
		rawPage, err := db.EventsPageWithFilter(ctx, filter, beforeMS, beforeID, limit)
		if err != nil {
			t.Fatalf("raw events page %d: %v", pageIndex, err)
		}
		projectedPage, _, available, err := db.UsageMonitoringEventsPage(ctx, filter, beforeMS, beforeID, limit)
		if err != nil {
			t.Fatalf("projected events page %d: %v", pageIndex, err)
		}
		if !available || !reflect.DeepEqual(projectedPage, rawPage) {
			t.Fatalf("events page %d mismatch available=%v\nprojection=%#v\nraw=%#v", pageIndex, available, projectedPage, rawPage)
		}
		for _, item := range projectedPage.Items {
			if _, ok := seen[item.ID]; ok {
				t.Fatalf("event %d appeared on multiple keyset pages", item.ID)
			}
			seen[item.ID] = struct{}{}
		}
		if !projectedPage.HasMore {
			break
		}
		if projectedPage.NextBeforeMS <= 0 || projectedPage.NextBeforeID <= 0 {
			t.Fatalf("page %d has_more without a complete cursor: %#v", pageIndex, projectedPage)
		}
		beforeMS = projectedPage.NextBeforeMS
		beforeID = projectedPage.NextBeforeID
		if pageIndex > wantItems {
			t.Fatal("keyset pagination did not terminate")
		}
	}
	if len(seen) != wantItems {
		t.Fatalf("keyset pagination returned %d unique items, want %d", len(seen), wantItems)
	}
}

func assertHeaderReadersMatchRaw(t *testing.T, ctx context.Context, db *store.Store, sinceMS int64, limit int) {
	t.Helper()
	raw, err := db.LatestHeaderSnapshots(ctx, sinceMS, limit)
	if err != nil {
		t.Fatalf("raw header snapshots: %v", err)
	}
	rolled, _, available, err := db.UsageMonitoringHeaderSnapshots(ctx, sinceMS, limit)
	if err != nil {
		t.Fatalf("rollup header snapshots: %v", err)
	}
	if !available {
		t.Fatal("rollup header snapshots unavailable")
	}
	if !reflect.DeepEqual(rolled, raw) {
		t.Fatalf("header snapshot mismatch\nrollup=%#v\nraw=%#v", rolled, raw)
	}
}

func assertSearchIndexCount(t *testing.T, ctx context.Context, sqlDB *sql.DB, query string, want int) {
	t.Helper()
	var count int
	if err := sqlDB.QueryRowContext(ctx, `select count(*) from usage_monitoring_event_search_v1 where search_text like ?`, "%"+query+"%").Scan(&count); err != nil {
		t.Fatalf("count search index query %q: %v", query, err)
	}
	if count != want {
		t.Fatalf("search index query %q count = %d, want %d", query, count, want)
	}
}

func catchUpMonitoringRepository(t *testing.T, ctx context.Context, db *store.Store) {
	t.Helper()
	for _, catchUp := range []func(context.Context, int, int64) (store.UsageMonitoringCatchUpResult, error){
		db.CatchUpUsageMonitoringProjection,
		db.CatchUpUsageMonitoringMetadata,
		db.CatchUpUsageMonitoringStats,
	} {
		for {
			result, err := catchUp(ctx, 2, time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("catch up monitoring repository: %v", err)
			}
			if !result.Pending {
				break
			}
		}
	}
}

func monitoringRepositoryEvent(
	hash string,
	timestampMS int64,
	modelID string,
	apiKeyHash string,
	account string,
	authIndex string,
	source string,
	failed bool,
	inputTokens int64,
	outputTokens int64,
	latencyMS int64,
) usage.Event {
	usedPercent := 42.5
	latency := latencyMS
	event := usage.Event{
		EventHash:              hash,
		TimestampMS:            timestampMS,
		Timestamp:              time.UnixMilli(timestampMS).UTC().Format(time.RFC3339Nano),
		Provider:               "codex",
		ExecutorType:           "codex",
		Model:                  modelID,
		ResolvedModel:          modelID,
		Endpoint:               "POST /v1/responses",
		Method:                 "POST",
		Path:                   "/v1/responses",
		AuthIndex:              authIndex,
		Source:                 source,
		SourceHash:             "hash-" + authIndex,
		APIKeyHash:             apiKeyHash,
		AccountSnapshot:        account,
		AuthLabelSnapshot:      "label-" + account,
		AuthFileSnapshot:       authIndex + ".json",
		AuthProviderSnapshot:   "codex",
		AuthProjectIDSnapshot:  "project-a",
		ServiceTier:            "default",
		InputTokens:            inputTokens,
		OutputTokens:           outputTokens,
		CachedTokens:           inputTokens / 10,
		CacheReadTokens:        inputTokens / 20,
		CacheCreationTokens:    inputTokens / 25,
		TotalTokens:            inputTokens + outputTokens,
		LatencyMS:              &latency,
		Failed:                 failed,
		HeaderQuotaUsedPercent: &usedPercent,
		HeaderQuotaPlanType:    "pro",
		HeaderTraceID:          "trace-" + hash,
		CreatedAtMS:            timestampMS,
	}
	if latencyMS == 0 {
		event.LatencyMS = nil
	}
	return event
}

func newMonitoringRepositoryStore(t *testing.T) (*sql.DB, *store.Store) {
	t.Helper()
	sqlDB, db := openMonitoringRepositoryStore(t, filepath.Join(t.TempDir(), "usage.sqlite"))
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB, db
}

func openMonitoringRepositoryStore(t *testing.T, path string) (*sql.DB, *store.Store) {
	t.Helper()
	sqlDB, err := sqliterepo.Open(path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return sqlDB, store.New(sqlDB)
}

func TestUsageMonitoringUnknownFailureName(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	err := db.RecordUsageMonitoringFailure(context.Background(), "unknown", errors.New(fmt.Sprint("boom")), time.Now().UnixMilli())
	if err == nil {
		t.Fatal("unknown rollup name unexpectedly accepted")
	}
}

func TestUsageMonitoringProviderFilterUsesSnapshotFirstPrecedence(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	day0 := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	fromMS := day0
	toMS := day0 + testDayMS

	overridden := monitoringRepositoryEvent(
		"provider-overridden",
		day0+time.Hour.Milliseconds(),
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-a",
		false,
		10,
		5,
		100,
	)
	overridden.Provider = "antigravity"
	overridden.AuthProviderSnapshot = "Codex"

	fallbackOnly := monitoringRepositoryEvent(
		"provider-fallback",
		day0+2*time.Hour.Milliseconds(),
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-a",
		false,
		20,
		10,
		200,
	)
	fallbackOnly.Provider = "antigravity"
	fallbackOnly.AuthProviderSnapshot = ""

	if _, err := db.InsertEvents(ctx, []usage.Event{overridden, fallbackOnly}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	assertMonitoringReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"codex"},
		IncludeFailed: true,
	})
	assertMonitoringReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"antigravity"},
		IncludeFailed: true,
	})
	assertProjectionCoreReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"codex"},
		IncludeFailed: true,
	})
	assertProjectionCoreReadersMatchRaw(t, ctx, db, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"antigravity"},
		IncludeFailed: true,
	})

	codexPage, _, available, err := db.UsageMonitoring.LoadEventsPage(ctx, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"codex"},
		IncludeFailed: true,
	}, 0, 0, 10)
	if err != nil {
		t.Fatalf("codex events page: %v", err)
	}
	if !available || len(codexPage.Items) != 1 || codexPage.Items[0].EventHash != "provider-overridden" {
		t.Fatalf("codex events page available=%v items=%#v", available, codexPage.Items)
	}

	agPage, _, available, err := db.UsageMonitoring.LoadEventsPage(ctx, store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"antigravity"},
		IncludeFailed: true,
	}, 0, 0, 10)
	if err != nil {
		t.Fatalf("antigravity events page: %v", err)
	}
	if !available || len(agPage.Items) != 1 || agPage.Items[0].EventHash != "provider-fallback" {
		t.Fatalf("antigravity events page available=%v items=%#v", available, agPage.Items)
	}
}

func TestUsageMonitoringWhitespaceProviderSnapshotFallsBackToProvider(t *testing.T) {
	_, db := newMonitoringRepositoryStore(t)
	ctx := context.Background()
	day0 := time.Date(2026, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli()
	fromMS := day0
	toMS := day0 + testDayMS

	whitespaceSnapshot := monitoringRepositoryEvent(
		"provider-whitespace",
		day0+time.Hour.Milliseconds(),
		"gpt-a",
		"key-a",
		"alice@example.com",
		"auth-a",
		"source-a",
		false,
		10,
		5,
		100,
	)
	whitespaceSnapshot.Provider = "codex"
	whitespaceSnapshot.AuthProviderSnapshot = "   "

	otherProvider := monitoringRepositoryEvent(
		"provider-other",
		day0+2*time.Hour.Milliseconds(),
		"gpt-a",
		"key-b",
		"bob@example.com",
		"auth-b",
		"source-b",
		false,
		20,
		10,
		200,
	)
	otherProvider.Provider = "antigravity"
	otherProvider.AuthProviderSnapshot = "antigravity"

	if _, err := db.InsertEvents(ctx, []usage.Event{whitespaceSnapshot, otherProvider}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpMonitoringRepository(t, ctx, db)

	codexFilter := store.AnalyticsFilter{
		FromMS:        fromMS,
		ToMS:          toMS,
		Providers:     []string{"codex"},
		IncludeFailed: true,
	}
	rawAccounts, err := db.AccountModelStatsWithFilter(ctx, codexFilter)
	if err != nil {
		t.Fatalf("raw codex accounts: %v", err)
	}
	rolledAccounts, _, available, err := db.UsageMonitoringAccountStats(ctx, codexFilter)
	if err != nil {
		t.Fatalf("rollup codex accounts: %v", err)
	}
	if !available || len(rawAccounts) != 1 || rawAccounts[0].AuthProviderSnapshot != "codex" || !reflect.DeepEqual(rolledAccounts, rawAccounts) {
		t.Fatalf("codex account stats available=%v rolled=%#v raw=%#v", available, rolledAccounts, rawAccounts)
	}

	rawAgg, err := db.AggregateWithFilter(ctx, codexFilter)
	if err != nil {
		t.Fatalf("raw codex aggregate: %v", err)
	}
	rolledAgg, _, available, err := db.UsageMonitoringAggregate(ctx, codexFilter)
	if err != nil {
		t.Fatalf("rollup codex aggregate: %v", err)
	}
	if !available || rawAgg.TotalCalls != 1 || !reflect.DeepEqual(rolledAgg, rawAgg) {
		t.Fatalf("codex aggregate available=%v rolled=%#v raw=%#v", available, rolledAgg, rawAgg)
	}

	// Verify projection-only partial day window also resolves "   " to "codex".
	partialFilter := store.AnalyticsFilter{
		FromMS:        day0 + 30*time.Minute.Milliseconds(),
		ToMS:          day0 + 90*time.Minute.Milliseconds(),
		Providers:     []string{"codex"},
		IncludeFailed: true,
	}
	projAccounts, _, available, err := db.UsageMonitoringAccountStats(ctx, partialFilter)
	if err != nil {
		t.Fatalf("projection codex accounts: %v", err)
	}
	if !available || !reflect.DeepEqual(projAccounts, rawAccounts) {
		t.Fatalf("projection codex accounts available=%v proj=%#v raw=%#v", available, projAccounts, rawAccounts)
	}

	codexPage, _, available, err := db.UsageMonitoring.LoadEventsPage(ctx, codexFilter, 0, 0, 10)
	if err != nil {
		t.Fatalf("codex events page: %v", err)
	}
	if !available || len(codexPage.Items) != 1 || codexPage.Items[0].EventHash != "provider-whitespace" {
		t.Fatalf("codex events page available=%v items=%#v", available, codexPage.Items)
	}
}
