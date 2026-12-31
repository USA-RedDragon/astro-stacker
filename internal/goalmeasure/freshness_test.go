package goalmeasure

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/goals"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
)

const (
	columnSubs           = "subs"
	columnMasterRevision = "master_revision"
	revisionLatest       = "latest"
)

func TestPassRemeasuresSameCountReplacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEnv(t)
	st := e.addStack(t, testObject, testFilter, 16)
	r := New(e.db, nil, e.objects, nil, Options{MaxSubs: 10})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	before := e.measurement(t, st.Object, st.Filter)
	var sub app.StackFrame
	if err := e.db.Where("stack_id = ?", st.ID).First(&sub).Error; err != nil {
		t.Fatal(err)
	}
	key := "replacement.xisf"
	e.objects.files[key] = e.objects.files[*sub.RegisteredKey]
	if err := e.db.Model(&sub).UpdateColumn("registered_key", key).Error; err != nil {
		t.Fatal(err)
	}
	// The published master uses the same key, sub count and effective hours.
	if err := e.db.Model(&st).UpdateColumn(columnMasterRevision, "replacement").Error; err != nil {
		t.Fatal(err)
	}
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	after := e.measurement(t, st.Object, st.Filter)
	if !after.MeasuredAt.After(before.MeasuredAt) || after.SubsTotal != st.Subs || after.Subs != 10 {
		t.Fatalf("same-count replacement not measured: before %v, after %v (sampled %d of %d)", before.MeasuredAt, after.MeasuredAt, after.Subs, after.SubsTotal)
	}
}

func TestPreviewMetadataDoesNotRemeasureMaster(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	st := e.addStack(t, testObject, testFilter, 10)
	r := New(e.db, nil, e.objects, nil, Options{})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	before := e.measurement(t, st.Object, st.Filter)
	if err := e.db.Model(&st).Update("crop_version", 7).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	after := e.measurement(t, st.Object, st.Filter)
	if !after.MeasuredAt.Equal(before.MeasuredAt) {
		t.Fatalf("non-material edit caused remeasurement: before %v, after %v", before.MeasuredAt, after.MeasuredAt)
	}
}

type blockedGetter struct {
	ObjectGetter
	once    sync.Once
	started chan struct{}
	resume  chan struct{}
}

func (g *blockedGetter) Get(ctx context.Context, key string) ([]byte, error) {
	g.once.Do(func() {
		close(g.started)
		select {
		case <-g.resume:
		case <-ctx.Done():
		}
	})
	return g.ObjectGetter.Get(ctx, key)
}

func TestSupersededMeasurementIsNotSaved(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]map[string]any{
		"published a newer master": {columnMasterRevision: "superseding-stamp"},
		"marked for rebuild":       {"needs_rebuild": true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertObsoleteMeasurementNotSaved(t, change)
		})
	}
}

func assertObsoleteMeasurementNotSaved(t *testing.T, change map[string]any) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEnv(t)
	st := e.addStack(t, testObject, testFilter, 10)
	g := &blockedGetter{ObjectGetter: e.objects, started: make(chan struct{}), resume: make(chan struct{})}
	callbacks := 0
	r := New(e.db, nil, g, nil, Options{OnMeasured: func(_, _ string) { callbacks++ }})
	done := make(chan error, 1)
	go func() { done <- r.Pass(ctx) }()
	select {
	case <-g.started:
	case err := <-done:
		t.Fatalf("measurement finished before the blocked fetch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("measurement did not start")
	}
	if err := e.db.Model(&st).UpdateColumns(change).Error; err != nil {
		t.Fatal(err)
	}
	close(g.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var measurements, masks int64
	if err := e.db.Model(&app.GoalMeasurement{}).Count(&measurements).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&app.GoalMask{}).Count(&masks).Error; err != nil {
		t.Fatal(err)
	}
	if measurements != 0 || masks != 0 || callbacks != 0 {
		t.Fatalf("superseded work escaped: measurements=%d masks=%d callbacks=%d", measurements, masks, callbacks)
	}
	const latest = "settled"
	if err := e.db.Model(&st).UpdateColumns(map[string]any{columnMasterRevision: latest, "needs_rebuild": false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	m := e.measurement(t, st.Object, st.Filter)
	if m.MasterRevision != latest || callbacks != 1 {
		t.Fatalf("latest master did not complete: %+v, callbacks=%d", m, callbacks)
	}
}

func TestMasterCommitCancelsSupersededFetch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEnv(t)
	st := e.addStack(t, testObject, testFilter, 10)
	g := &blockedGetter{ObjectGetter: e.objects, started: make(chan struct{}), resume: make(chan struct{})}
	defer close(g.resume)
	r := New(e.db, nil, g, nil, Options{})
	done := make(chan error, 1)
	go func() { done <- r.Pass(ctx) }()
	select {
	case <-g.started:
	case err := <-done:
		t.Fatalf("measurement finished before the blocked fetch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("measurement did not reach the blocked fetch")
	}
	if err := r.MasterChange(ctx, st.Object, st.Filter, func() error {
		return e.db.Model(&st).UpdateColumn(columnMasterRevision, "changed").Error
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || e.objects.gets > 1 {
			t.Fatalf("obsolete measurement did more work: fetched %d, error %v", e.objects.gets, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("superseded fetch was not cancelled by the master commit")
	}
}

func TestConsumersWithholdMetricsAfterMasterChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.addGoalTables(t)
	if err := e.sched.Exec(`INSERT INTO ts_goal VALUES ('g-synth', 'H-a', 0, 1, NULL, 1, NULL, '2026-10-10T06:06:24Z')`).Error; err != nil {
		t.Fatal(err)
	}
	st := e.addStack(t, testObject, testFilter, 10)
	r := New(e.db, e.sched, e.objects, nil, Options{Publish: goals.PublishOn})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	key := goals.Key{Object: st.Object, Filter: st.Filter}
	rows, err := goals.Lookup(ctx, e.db, nil, []goals.Key{key})
	if err != nil || rows[key].SNR <= 0 {
		t.Fatalf("current app measurement not found: %+v, %v", rows, err)
	}
	type wire struct {
		SNR, Depth, Progress, EffectiveHours, HoursNeeded *float64
		Done                                              bool
		MeasuredAt                                        *time.Time
		State                                             *string
		MinSubs, SubLimit, StackSubs                      *int
	}
	read := func() wire {
		t.Helper()
		var w wire
		if err := e.sched.Table(goals.ProgressTable).Where("target_guid = ? AND filter = ?", "g-synth", testFilter).Take(&w).Error; err != nil {
			t.Fatal(err)
		}
		return w
	}
	if got := read(); !got.Done || got.SNR == nil || got.Progress == nil || got.MeasuredAt == nil {
		t.Fatalf("bad initial scheduler row: %+v", got)
	}
	if err := e.db.Model(&st).Updates(map[string]any{columnMasterRevision: "smaller-master", columnSubs: 9}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Done || got.SNR != nil || got.Depth != nil || got.Progress != nil || got.MeasuredAt != nil || got.EffectiveHours != nil ||
		got.HoursNeeded != nil || got.MinSubs != nil || got.SubLimit != nil || got.State == nil || *got.State != goals.StateCollecting || got.StackSubs == nil || *got.StackSubs != 9 {
		t.Errorf("stale metrics or a premature completion limit escaped to scheduler: %+v", got)
	}
	rows, err = goals.Lookup(ctx, e.db, nil, []goals.Key{key})
	if err != nil || len(rows) != 0 {
		t.Errorf("stale app measurement was returned: %+v, %v", rows, err)
	}
}

func TestMatureMasterRetainsHistoryThroughInsufficientRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.addGoalTables(t)
	if err := e.sched.Exec(`INSERT INTO ts_goal VALUES ('g-synth', 'H-a', 0, 1, NULL, 1, NULL, '2026-10-10T06:06:24Z')`).Error; err != nil {
		t.Fatal(err)
	}
	st := e.addStack(t, testObject, testFilter, 10)
	r := New(e.db, e.sched, e.objects, nil, Options{Publish: goals.PublishOn})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&app.StackFrame{}).Where("stack_id = ? AND id > ?", st.ID, 7).UpdateColumn("status", app.StackStatusMoon).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&st).UpdateColumns(map[string]any{columnMasterRevision: "small", columnSubs: 7}).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if m := e.measurement(t, st.Object, st.Filter); m.Error == nil || !m.WasMeasured {
		t.Fatalf("insufficient rebuild lost mature history: %+v", m)
	}
	if err := e.db.Model(&st).UpdateColumns(map[string]any{columnMasterRevision: "regrown", columnSubs: 10}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	var w readinessOut
	if err := e.sched.Table(goals.ProgressTable).Take(&w).Error; err != nil || w.MinSubs != nil || w.StackSubs == nil || *w.StackSubs != 10 || w.Progress != nil {
		t.Fatalf("regrown master can be completed without new measurements: %+v %v", w, err)
	}
}

func TestWaitingReadinessIsWithdrawnBeforeShrink(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.addGoalTables(t)
	if err := e.sched.Exec(`INSERT INTO ts_goal VALUES ('g-synth', 'H-a', 0, 1, NULL, 1, NULL, '2026-10-10T06:06:24Z')`).Error; err != nil {
		t.Fatal(err)
	}
	st := e.addStack(t, testObject, testFilter, goals.MinSubs)
	r := New(e.db, e.sched, e.objects, nil, Options{Publish: goals.PublishOn})
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	read := func() readinessOut {
		t.Helper()
		var got readinessOut
		if err := e.sched.Table(goals.ProgressTable).Take(&got).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := read(); got.StackSubs == nil || *got.StackSubs != goals.MinSubs || got.MinSubs == nil || *got.MinSubs != goals.MinSubs {
		t.Fatalf("first measurement threshold changed: %+v", got)
	}
	if err := r.MasterChange(ctx, st.Object, st.Filter, func() error {
		if got := read(); got.StackSubs != nil || got.MinSubs != nil {
			t.Fatalf("old completed collection threshold survived shrink: %+v", got)
		}
		return e.db.Model(&st).UpdateColumns(map[string]any{columnMasterRevision: "smaller-first-master", columnSubs: goals.MinSubs - 1}).Error
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.StackSubs == nil || *got.StackSubs != goals.MinSubs-1 || got.MinSubs == nil || *got.MinSubs != goals.MinSubs {
		t.Fatalf("first collection did not resume at the published count: %+v", got)
	}
}

func TestPublishDoesNotUseSupersededSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.addGoalTables(t)
	if err := e.sched.Exec(`INSERT INTO ts_goal VALUES ('g-synth', 'H-a', 0, 1, NULL, 1, NULL, '2026-10-10T06:06:24Z')`).Error; err != nil {
		t.Fatal(err)
	}
	st := e.addStack(t, testObject, testFilter, 10)
	r := New(e.db, e.sched, e.objects, nil, Options{Publish: goals.PublishOn})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	var changed bool
	r.pub.Now = func() time.Time {
		// The publisher has already loaded its measurement snapshot by the
		// time it asks for the clock to load moving-target inputs.
		if !changed {
			changed = true
			if err := e.db.Model(&st).UpdateColumn(columnMasterRevision, "newer").Error; err != nil {
				t.Fatal(err)
			}
		}
		return time.Now()
	}
	if _, err := r.Publish(ctx); err != nil || !changed {
		t.Fatalf("publisher did not reach the post-read gate: %v", err)
	}
	var metrics int64
	if err := e.sched.Table(goals.ProgressTable).Where("snr IS NOT NULL OR done <> 0 OR measured_at IS NOT NULL").Count(&metrics).Error; err != nil {
		t.Fatal(err)
	}
	if metrics != 0 {
		t.Fatal("an old measurement was published after its master changed")
	}
}

func TestDequeuedMasterMeasuresLatestOfABurst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	queued := e.addStack(t, testObject, testFilter, 10)
	r := New(e.db, nil, e.objects, nil, Options{})
	for _, revision := range []string{"second", "third", revisionLatest} {
		if err := e.db.Model(&queued).UpdateColumn(columnMasterRevision, revision).Error; err != nil {
			t.Fatal(err)
		}
		r.Kick(queued.Object, queued.Filter)
	}
	// The worker received its queued snapshot before the burst. It should
	// open the newest inputs once, not spend a slot on the obsolete snapshot.
	queued.MasterRevision = "legacy"
	r.measureOne(ctx, queued, nil, nil)
	m := e.measurement(t, queued.Object, queued.Filter)
	if m.MasterRevision != revisionLatest || e.objects.gets != 10 {
		t.Fatalf("measured revision %q with %d sub fetches; want latest with 10", m.MasterRevision, e.objects.gets)
	}
}

func TestUnpublishedSubMembershipIsNotMeasured(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	st := e.addStack(t, testObject, testFilter, 10)
	var sub app.StackFrame
	if err := e.db.Where("stack_id = ?", st.ID).First(&sub).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&sub).UpdateColumn("status", app.StackStatusMoon).Error; err != nil {
		t.Fatal(err)
	}
	r := New(e.db, nil, e.objects, nil, Options{})
	if err := r.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := e.db.Model(&app.GoalMeasurement{}).Count(&n).Error; err != nil || n != 0 || e.objects.gets != 0 {
		t.Fatalf("measured inputs that don't match the master: rows=%d fetches=%d error=%v", n, e.objects.gets, err)
	}
}

func TestSchedulerMetricsAreClearedBeforeMasterCommit(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		name := "readiness schema"
		if legacy {
			name = "legacy schema"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			e := newEnv(t)
			e.addGoalTables(t)
			if legacy {
				for _, col := range []string{"state", "reason", "stack_subs", "min_subs", "sub_limit"} {
					if err := e.sched.Exec("ALTER TABLE ts_goal_progress DROP COLUMN " + col).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := e.sched.Exec(`INSERT INTO ts_goal VALUES ('g-synth', 'Ha', 0, 1, NULL, 1, NULL, '2026-10-10T06:06:24Z')`).Error; err != nil {
				t.Fatal(err)
			}
			st := e.addStack(t, testObject, testFilter, 10)
			r := New(e.db, e.sched, e.objects, nil, Options{Publish: goals.PublishOn})
			if err := r.Pass(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Publish(ctx); err != nil {
				t.Fatal(err)
			}
			if err := e.sched.Exec(`INSERT INTO ts_goal_progress (target_guid, filter, kind, done, snr) VALUES
				('g-other', 'Ha', 0, 1, 10), ('g-synth', 'OIII', 0, 1, 10)`).Error; err != nil {
				t.Fatal(err)
			}
			assertRows := func(want int64) {
				t.Helper()
				var n int64
				if err := e.sched.Table(goals.ProgressTable).Where("snr IS NOT NULL OR done <> 0 OR measured_at IS NOT NULL").Count(&n).Error; err != nil || n != want {
					t.Fatalf("scheduler had %d measured rows, want %d: %v", n, want, err)
				}
			}
			assertRows(3)
			change := func() error {
				assertRows(2)
				return e.db.Model(&st).UpdateColumn(columnMasterRevision, "newer").Error
			}
			if err := r.pub.MasterChange(ctx, st.Object, st.Filter, change); err != nil {
				t.Fatal(err)
			}
			assertRows(2)
		})
	}
}
