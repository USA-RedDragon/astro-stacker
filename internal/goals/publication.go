package goals

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/bodies"
	"github.com/USA-RedDragon/astro-stacker/internal/frameheader"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/USA-RedDragon/astro-stacker/internal/store/tables"
	"gorm.io/gorm"
)

const (
	progressWithdrawTimeout = 5 * time.Second
	progressPublishTimeout  = 30 * time.Second
)

func (p *Publisher) lockCommit(ctx context.Context) (func(), error) {
	p.commitOnce.Do(func() { p.commitGate = make(chan struct{}, 1) })
	select {
	case p.commitGate <- struct{}{}:
		return func() { <-p.commitGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// MasterChange withdraws exported metrics before changing a master. The
// app and scheduler databases cannot commit together: invalidating first
// can leave progress pending on a failed write, but never leave committed
// progress describing the wrong master. Publish shares this interlock.
// An empty filter covers an entire target, as in a reference reset.
func (p *Publisher) MasterChange(ctx context.Context, object, filter string, change func() error) error {
	if p.Mode != PublishOn || p.Sched == nil {
		return change()
	}
	probe, cancel := context.WithTimeout(ctx, progressWithdrawTimeout)
	defer cancel()
	unlock, err := p.lockCommit(probe)
	if err != nil {
		return fmt.Errorf("wait to withdraw goal progress for %s %s: %w", object, filter, err)
	}
	defer unlock()
	if err := p.withdraw(probe, object, filter); err != nil {
		return fmt.Errorf("withdraw goal progress before changing %s %s: %w", object, filter, err)
	}
	return change()
}

func (p *Publisher) withdraw(ctx context.Context, object, filter string) error {
	if has, err := tables.Has(ctx, p.Sched, ProgressTable); err != nil || !has {
		return err
	}
	stored, err := bodies.TargetsByName(ctx, p.Sched)
	if err != nil {
		return err
	}
	if _, moving := bodies.OwnBody(stored, object); moving {
		return nil // night-based progress doesn't derive from this master
	}
	tm, err := loadTargetMap(ctx, p.App, p.Sched)
	if err != nil {
		return err
	}
	var guids, filters []string
	if guid := tm.guids[object]; guid != "" {
		guids = append(guids, guid)
	}
	q := p.App.WithContext(ctx).Model(&app.GoalMeasurement{}).Where("object = ?", object)
	if filter == "" {
		if err := p.App.WithContext(ctx).Model(&app.Stack{}).Where("object = ?", object).Pluck("filter", &filters).Error; err != nil {
			return err
		}
	} else {
		filters = append(filters, filter)
		q = q.Where("filter = ?", filter)
	}
	var ms []app.GoalMeasurement
	if err := q.Select("filter", "target_guid").Find(&ms).Error; err != nil {
		return err
	}
	for _, m := range ms {
		if m.TargetGUID != "" && !slices.Contains(guids, m.TargetGUID) {
			guids = append(guids, m.TargetGUID)
		}
		if !slices.Contains(filters, m.Filter) {
			filters = append(filters, m.Filter)
		}
	}
	if len(guids) == 0 || len(filters) == 0 {
		return nil
	}
	return p.withdrawRows(ctx, guids, filters)
}

func (p *Publisher) withdrawRows(ctx context.Context, guids, filters []string) error {
	readiness, err := HasReadinessColumns(ctx, p.Sched)
	if err != nil {
		return err
	}
	where := `measured_at IS NOT NULL OR done <> 0 OR snr IS NOT NULL OR depth IS NOT NULL OR progress IS NOT NULL
		OR achieved_value IS NOT NULL OR effective_hours IS NOT NULL OR hours_needed IS NOT NULL OR gain_per_hour_pct IS NOT NULL
		OR plateau <> 0 OR low_confidence <> 0`
	if readiness {
		where += " OR stack_subs IS NOT NULL OR min_subs IS NOT NULL OR sub_limit IS NOT NULL"
	}
	var rows []progressRow
	if err := p.Sched.WithContext(ctx).Table(ProgressTable).Select("target_guid", "filter").Where("target_guid IN ?", guids).
		Where(where).Scan(&rows).Error; err != nil || len(rows) == 0 {
		return err
	}
	values := (progressRow{}).measurementFields()
	if readiness {
		values[ColumnState], values[ColumnReason] = StateCollecting, ReasonMeasurementPending
		// The previous count is no longer safe here, including for a filter
		// collecting its first subs. Publish restores initial limits from the
		// actual new count (or the old one if the master write failed).
		values[ColumnStackSubs], values[ColumnMinSubs], values[ColumnSubLimit] = nil, nil, nil
	}
	return p.Sched.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, r := range rows {
			if !slices.Contains(filters, frameheader.NormalizeFilter(r.Filter)) {
				continue
			}
			if err := tx.Table(ProgressTable).Where("target_guid = ? AND filter = ?", r.TargetGUID, r.Filter).Updates(values).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *Publisher) currentMasters(ctx context.Context, want []wantedProgress) (map[Key]app.Stack, error) {
	var objects []string
	seen := make(map[string]bool)
	for _, w := range want {
		if m := w.master; m != nil && !seen[m.Object] {
			seen[m.Object] = true
			objects = append(objects, m.Object)
		}
	}
	out := make(map[Key]app.Stack)
	if len(objects) == 0 {
		return out, nil
	}
	var stacks []app.Stack
	if err := p.App.WithContext(ctx).Select("id", "object", "filter", "subs", "master_revision", "goal_inputs_dirty").
		Where("object IN ? AND subs > 0", objects).Find(&stacks).Error; err != nil {
		return nil, fmt.Errorf("recheck goal progress master revisions: %w", err)
	}
	for _, s := range stacks {
		out[Key{s.Object, s.Filter}] = s
	}
	return out, nil
}

func (w wantedProgress) revalidate(current map[Key]app.Stack, readiness bool) wantedProgress {
	m := w.master
	if m == nil {
		return w
	}
	s := current[Key{m.Object, m.Filter}]
	if !s.GoalInputsDirty && s.ID == m.StackID && s.MasterRevision == m.MasterRevision && s.Subs == m.SubsTotal {
		return w
	}
	r := progressRow{TargetGUID: w.row.TargetGUID, Filter: w.row.Filter, Kind: w.row.Kind, GoalValue: w.row.GoalValue}
	if readiness {
		r.setReadiness(Ready(nil, nil, s.Subs))
		if (m.Error == nil || m.WasMeasured) && s.Subs >= MinSubs {
			r.awaitMeasurement(&s.Subs)
		}
	}
	w.row = r
	w.prog = Progress{Object: m.Object, Filter: w.prog.Filter, TargetGUID: w.prog.TargetGUID, Kind: w.prog.Kind, Goal: w.prog.Goal}
	return w
}

func (r progressRow) measurementFields() map[string]any {
	return map[string]any{
		"achieved_value": r.AchievedValue, "progress": r.Progress, "snr": r.SNR, "depth": r.Depth,
		"effective_hours": r.EffectiveHours, "hours_needed": r.HoursNeeded, "gain_per_hour_pct": r.GainPerHourPct,
		"plateau": r.Plateau, "low_confidence": r.LowConfidence, "done": r.Done, "measured_at": r.MeasuredAt,
	}
}

func (r *progressRow) awaitMeasurement(subs *int) {
	// The scheduler completes a collecting filter at MinSubs. A mature master
	// awaiting a fresh measurement is not collecting its initial subs.
	r.State, r.Reason = new(StateCollecting), new(ReasonMeasurementPending)
	r.StackSubs, r.MinSubs, r.SubLimit = subs, nil, nil
}
