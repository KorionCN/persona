package taskworkspace

import (
	"fmt"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/modules/task-workspace/okr/okrwire"
	"pgregory.net/rapid"
)

func TestReconcileSeriesExcludesPostMigrationObservationFromLastMeasuredAt(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := base.Add(10 * 24 * time.Hour) // 10 days after obs-1 -> well past 24h stale threshold

	baseline := 100.0
	target := 120.0
	metric := okrwire.MetricSpec{
		ID:                "metric-1",
		DirectionID:       "dir-1",
		Title:             "Throughput",
		Unit:              "ops",
		Direction:         okrwire.HigherIsBetter,
		Baseline:          &baseline,
		Target:            &target,
		DefinitionVersion: "v1",
	}
	series := okrwire.MetricSeries{
		ID:              "series-1",
		MetricID:        metric.ID,
		EnvFingerprint:  "prod",
		Role:            okrwire.SeriesPrimary,
		ExpectedCadence: 12 * time.Hour,
		StaleAfter:      24 * time.Hour,
	}
	snapshot := okrwire.CycleSnapshot{
		Metrics: []okrwire.MetricSpec{metric},
		Series:  []okrwire.MetricSeries{series},
	}

	t.Run("migrated newer observation does not refresh LastMeasuredAt or mark stale series fresh", func(t *testing.T) {
		obs := []okrwire.Observation{
			{
				ID:                "obs-1",
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             100,
				MeasuredAt:        base,
				DefinitionVersion: "v1",
			},
			{
				ID:                "obs-2-migrated",
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             150,
				MeasuredAt:        now, // just arrived, but incompatible v2 definition
				DefinitionVersion: "v2",
			},
		}

		store := &okrStore{}
		state, err := store.reconcileSeries(snapshot, series, obs, now)
		if err != nil {
			t.Fatalf("reconcileSeries failed: %v", err)
		}
		if state.Migration == nil {
			t.Fatal("expected DefinitionMigration to be detected")
		}
		if !state.LastMeasuredAt.Equal(base) {
			t.Fatalf("LastMeasuredAt = %v, want reconciled obs-1 time %v (post-migration obs-2 leaked)", state.LastMeasuredAt, base)
		}
		if state.FreshnessState != okrwire.FreshnessStale {
			t.Fatalf("FreshnessState = %q, want %q for 10-day-old reconciled obs-1", state.FreshnessState, okrwire.FreshnessStale)
		}
		if state.CollectionState != okrwire.CollectionOffline {
			t.Fatalf("CollectionState = %q, want %q", state.CollectionState, okrwire.CollectionOffline)
		}
	})

	t.Run("mainline-ordered series with timestamp-less current does not inherit migrated observation timestamp", func(t *testing.T) {
		order1, order2 := uint64(1), uint64(2)
		obs := []okrwire.Observation{
			{
				ID:                "obs-1",
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             100,
				MainlineOrder:     &order1,
				DefinitionVersion: "v1",
			},
			{
				ID:                "obs-2-migrated",
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             150,
				MainlineOrder:     &order2,
				MeasuredAt:        now,
				DefinitionVersion: "v2",
			},
		}

		store := &okrStore{}
		state, err := store.reconcileSeries(snapshot, series, obs, now)
		if err != nil {
			t.Fatalf("reconcileSeries failed: %v", err)
		}
		if !state.LastMeasuredAt.IsZero() {
			t.Fatalf("LastMeasuredAt = %v, want zero because reconciled obs-1 has no timestamp", state.LastMeasuredAt)
		}
		if state.HasTimestamps {
			t.Fatal("HasTimestamps = true, want false when reconciled observation lacks timestamp")
		}
	})
}

func TestRapidReconciledMeasuredAtExcludesPostMigration(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		preCount := rapid.IntRange(1, 5).Draw(rt, "preCount")
		postCount := rapid.IntRange(1, 4).Draw(rt, "postCount")
		gapHours := rapid.IntRange(48, 240).Draw(rt, "gapHours")

		baseline := 10.0
		metric := okrwire.MetricSpec{
			ID:                "m-rapid",
			DirectionID:       "dir-1",
			Title:             "Latency",
			Direction:         okrwire.LowerIsBetter,
			Baseline:          &baseline,
			DefinitionVersion: "v1",
		}
		series := okrwire.MetricSeries{
			ID:              "s-rapid",
			MetricID:        metric.ID,
			EnvFingerprint:  "prod",
			Role:            okrwire.SeriesPrimary,
			ExpectedCadence: 12 * time.Hour,
			StaleAfter:      24 * time.Hour,
		}
		snapshot := okrwire.CycleSnapshot{
			Metrics: []okrwire.MetricSpec{metric},
			Series:  []okrwire.MetricSeries{series},
		}

		var obs []okrwire.Observation
		var wantLatest time.Time
		cur := base
		for i := range preCount {
			cur = cur.Add(time.Duration(rapid.IntRange(1, 6).Draw(rt, "stepH")) * time.Hour)
			wantLatest = cur
			obs = append(obs, okrwire.Observation{
				ID:                okrwire.ObservationID(fmt.Sprintf("pre-%d", i)),
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             float64(10 + i),
				MeasuredAt:        cur,
				DefinitionVersion: "v1",
			})
		}
		postTime := cur.Add(time.Duration(gapHours) * time.Hour)
		for i := range postCount {
			postTime = postTime.Add(time.Hour)
			obs = append(obs, okrwire.Observation{
				ID:                okrwire.ObservationID(fmt.Sprintf("post-%d", i)),
				SeriesID:          series.ID,
				EnvFingerprint:    series.EnvFingerprint,
				Value:             float64(100 + i),
				MeasuredAt:        postTime,
				DefinitionVersion: "v2",
			})
		}

		now := postTime.Add(time.Minute)
		store := &okrStore{}
		state, err := store.reconcileSeries(snapshot, series, obs, now)
		if err != nil {
			rt.Fatalf("reconcileSeries failed: %v", err)
		}
		if !state.LastMeasuredAt.Equal(wantLatest) {
			rt.Fatalf("LastMeasuredAt = %v, want last pre-migration time %v (post=%v)", state.LastMeasuredAt, wantLatest, postTime)
		}
		if state.FreshnessState != okrwire.FreshnessStale {
			rt.Fatalf("FreshnessState = %q, want stale when pre-migration reading is %dh old", state.FreshnessState, gapHours)
		}
	})
}
