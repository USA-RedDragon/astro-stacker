package goals

import (
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/frameheader"
	"github.com/USA-RedDragon/astro-stacker/internal/sky"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/USA-RedDragon/astro-stacker/internal/store/tables"
	"github.com/USA-RedDragon/astro-stacker/internal/tslink"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	GoalTable     = "ts_goal"
	ProgressTable = "ts_goal_progress"
)

const (
	PublishOff    = "off"
	PublishDryRun = "dry-run"
	PublishOn     = "on"
)

const (
	kindSNR   = 0
	kindDepth = 1
)

type goalRow struct {
	TargetGUID  string
	Filter      string
	Kind        int
	SNRGoal     *float64
	DepthGoal   *float64
	PlateauStop *int
	Region      *string
	UpdatedAt   rowTime
}

type rowTime struct {
	t *time.Time
}

func (s rowTime) Value() (driver.Value, error) {
	if s.t == nil {
		return "", nil
	}
	return *s.t, nil
}

func (s *rowTime) Scan(v any) error {
	s.t = nil
	var text string
	switch x := v.(type) {
	case nil:
		return nil
	case time.Time:
		s.t = &x
		return nil
	case string:
		text = x
	case []byte:
		text = string(x)
	default:
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, text); err == nil {
			s.t = &t
			return nil
		}
	}
	return nil
}

// targetMap links targets and objects. pos is each target's RA and Dec in degrees, left out at 0, 0, which
// is how the scheduler stores a target without coordinates.
type targetMap struct {
	objects map[string][]string
	pos     map[string][2]float64
	guids   map[string]string
	links   map[string]tslink.ObjectLink
	known   map[string]bool
	names   map[string]string
}

func loadTargetMap(ctx context.Context, appDB, sched *gorm.DB) (targetMap, error) {
	targets, err := tslink.Targets(ctx, sched)
	if err != nil {
		return targetMap{}, err
	}
	links, err := tslink.ObjectLinks(ctx, appDB, targets)
	if err != nil {
		return targetMap{}, err
	}
	guids := make(map[string]string, len(links))
	for obj, l := range links {
		guids[obj] = l.TargetGUID
	}
	known := make(map[string]bool, len(targets))
	names := make(map[string]string, len(targets))
	pos := make(map[string][2]float64, len(targets))
	for _, t := range targets {
		if t.GUID != "" {
			known[t.GUID] = true
			names[t.GUID] = t.Name
		}
		if t.GUID != "" && (t.RA != 0 || t.Dec != 0) {
			pos[t.GUID] = [2]float64{t.RA, t.Dec}
		}
	}
	return targetMap{objects: tslink.TargetObjects(guids), pos: pos, guids: guids, links: links, known: known, names: names}, nil
}

func ObjectGUIDs(ctx context.Context, appDB, sched *gorm.DB) (map[string]string, error) {
	m, err := loadTargetMap(ctx, appDB, sched)
	return m.guids, err
}

func ObjectLinks(ctx context.Context, appDB, sched *gorm.DB) (map[string]tslink.ObjectLink, error) {
	m, err := loadTargetMap(ctx, appDB, sched)
	return m.links, err
}

func loadGoalRows(ctx context.Context, sched *gorm.DB) ([]goalRow, bool, error) {
	if has, err := tables.Has(ctx, sched, GoalTable); err != nil || !has {
		return nil, false, err
	}
	var rows []goalRow
	if err := sched.WithContext(ctx).Table(GoalTable).
		Select("target_guid, filter, kind, snr_goal, depth_goal, plateau_stop, region, updated_at").
		Order("target_guid, filter").Scan(&rows).Error; err != nil {
		return nil, true, fmt.Errorf("load goals: %w", err)
	}
	return rows, true, nil
}

func loadPlanFilters(ctx context.Context, sched *gorm.DB, tm targetMap) (map[Key]string, error) {
	out := map[Key]string{}
	for _, t := range []string{"exposureplan", "exposuretemplate"} {
		if has, err := tables.Has(ctx, sched, t); err != nil || !has {
			return out, err
		}
	}
	var rows []struct {
		GUID       string
		Filtername string
	}
	if err := sched.WithContext(ctx).Table("exposureplan e").
		Select("coalesce(t.guid, '') AS guid, et.filtername AS filtername").
		Joins(`JOIN target t ON t."Id" = e.targetid`).
		Joins(`JOIN exposuretemplate et ON et."Id" = e."exposureTemplateId"`).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load exposure plan filters: %w", err)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].GUID != rows[j].GUID {
			return rows[i].GUID < rows[j].GUID
		}
		return rows[i].Filtername < rows[j].Filtername
	})
	for _, r := range rows {
		for _, obj := range tm.objects[r.GUID] {
			k := Key{Object: obj, Filter: frameheader.NormalizeFilter(r.Filtername)}
			if _, ok := out[k]; !ok {
				out[k] = r.Filtername
			}
		}
	}
	return out, nil
}

func (r goalRow) goal(filter string) Goal {
	g := DefaultGoal(filter)
	g.TargetGUID = r.TargetGUID
	if r.Kind == kindDepth {
		g.Kind = KindDepth
	}
	if r.SNRGoal != nil && *r.SNRGoal > 0 {
		g.SNR = *r.SNRGoal
	}
	if r.DepthGoal != nil && *r.DepthGoal > 0 {
		g.Depth = *r.DepthGoal
	}
	if r.PlateauStop != nil {
		g.PlateauStop = *r.PlateauStop != 0
	}
	if r.Region != nil {
		if pts, err := ParseRegion(*r.Region); err == nil && len(pts) >= 3 {
			g.Region = pts
		} else if err != nil {
			slog.Warn("Ignoring a goal's region that is not JSON points", "target_guid", r.TargetGUID, "filter", r.Filter, "error", err)
		}
	}
	return g
}

func newer(a, b *time.Time) bool {
	switch {
	case a == nil:
		return false
	case b == nil:
		return true
	}
	return a.After(*b)
}

func LoadGoals(ctx context.Context, appDB, sched *gorm.DB) (map[Key]Goal, map[Key]string, error) {
	tm, err := loadTargetMap(ctx, appDB, sched)
	if err != nil {
		return nil, nil, err
	}
	return loadGoals(ctx, sched, tm)
}

func LoadGoalsAndLinks(ctx context.Context, appDB, sched *gorm.DB) (map[Key]Goal, map[string]tslink.ObjectLink, error) {
	tm, err := loadTargetMap(ctx, appDB, sched)
	if err != nil {
		return nil, nil, err
	}
	gs, _, err := loadGoals(ctx, sched, tm)
	return gs, tm.links, err
}

func loadGoals(ctx context.Context, sched *gorm.DB, tm targetMap) (map[Key]Goal, map[Key]string, error) {
	filters, err := loadPlanFilters(ctx, sched, tm)
	if err != nil {
		return nil, nil, err
	}
	rows, _, err := loadGoalRows(ctx, sched)
	if err != nil {
		return nil, nil, err
	}
	goals := map[Key]Goal{}
	stamp := map[Key]*time.Time{}
	for _, r := range rows {
		for _, obj := range tm.objects[r.TargetGUID] {
			k := Key{Object: obj, Filter: frameheader.NormalizeFilter(r.Filter)}
			if _, seen := goals[k]; seen && !newer(r.UpdatedAt.t, stamp[k]) {
				continue
			}
			goals[k] = r.goal(k.Filter)
			stamp[k] = r.UpdatedAt.t
			if _, ok := filters[k]; !ok {
				filters[k] = r.Filter
			}
		}
	}
	return goals, filters, nil
}

func RegionHash(region []Point) string {
	if len(region) < 3 {
		return ""
	}
	b, err := json.Marshal(region)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

type progressRow struct {
	TargetGUID     string
	Filter         string
	Kind           int
	GoalValue      *float64
	AchievedValue  *float64
	Progress       *float64
	SNR            *float64
	Depth          *float64
	EffectiveHours *float64
	HoursNeeded    *float64
	GainPerHourPct *float64
	Plateau        int
	LowConfidence  int
	Done           int
	MeasuredAt     *time.Time
	NightQuality   *float64
	NightQualityAt *time.Time
	SeasonBoost    *float64
	State          *string
	Reason         *string
	StackSubs      *int
	MinSubs        *int
	SubLimit       *int
	ScoreCut       *float64
	ExpectedScore  *float64
}

func ptr(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func toRow(guid, filter string, p Progress, depth *float64) progressRow {
	kind := kindSNR
	if p.Kind == KindDepth {
		kind = kindDepth
	}
	at := p.MeasuredAt.UTC()
	r := progressRow{
		TargetGUID: guid, Filter: filter, Kind: kind,
		GoalValue: ptr(p.Goal), AchievedValue: ptr(p.Achieved), Progress: ptr(p.Progress), SNR: ptr(p.SNR),
		EffectiveHours: ptr(p.EffectiveHours), HoursNeeded: ptr(p.HoursNeeded), GainPerHourPct: ptr(p.GainPerHourPct),
		Plateau: boolInt(p.Plateau), LowConfidence: boolInt(p.LowConfidence), Done: boolInt(p.Done), MeasuredAt: &at,
	}
	if depth != nil {
		r.Depth = ptr(*depth)
	}
	return r
}

func sameFloat(a, b *float64) bool {
	switch {
	case a == nil || b == nil:
		return a == nil && b == nil
	case *a == *b:
		return true
	}
	return math.Abs(*a-*b) <= 1e-9*math.Max(1, math.Max(math.Abs(*a), math.Abs(*b)))
}

func sameMeasuredAt(a, b *time.Time) bool {
	// SQL stores may retain only millisecond precision.
	return (a == nil && b == nil) || (a != nil && b != nil && a.UnixMilli() == b.UnixMilli())
}

func sameInt(a, b *int) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func sameText(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (r *progressRow) setReadiness(rd Readiness) {
	r.State, r.StackSubs, r.MinSubs, r.SubLimit = &rd.State, &rd.StackSubs, &rd.MinSubs, &rd.SubLimit
	r.Reason = nil
	if rd.Reason != "" {
		r.Reason = &rd.Reason
	}
}

func (r progressRow) sameReadiness(o progressRow) bool {
	return sameText(r.State, o.State) && sameText(r.Reason, o.Reason) && sameInt(r.StackSubs, o.StackSubs) &&
		sameInt(r.MinSubs, o.MinSubs) && sameInt(r.SubLimit, o.SubLimit)
}

func (r progressRow) same(o progressRow, signals, readiness, pass bool) bool {
	if pass && !r.samePass(o) {
		return false
	}
	if readiness && !r.sameReadiness(o) {
		return false
	}
	if signals && (!sameFloat(r.NightQuality, o.NightQuality) || !sameNightQualityAt(r.NightQualityAt, o.NightQualityAt) || !sameFloat(r.SeasonBoost, o.SeasonBoost)) {
		return false
	}
	return r.Kind == o.Kind && r.Plateau == o.Plateau && r.LowConfidence == o.LowConfidence && r.Done == o.Done &&
		sameMeasuredAt(r.MeasuredAt, o.MeasuredAt) &&
		sameFloat(r.GoalValue, o.GoalValue) && sameFloat(r.AchievedValue, o.AchievedValue) && sameFloat(r.Progress, o.Progress) &&
		sameFloat(r.SNR, o.SNR) && sameFloat(r.Depth, o.Depth) && sameFloat(r.EffectiveHours, o.EffectiveHours) &&
		sameFloat(r.HoursNeeded, o.HoursNeeded) && sameFloat(r.GainPerHourPct, o.GainPerHourPct)
}

type Publisher struct {
	App          *gorm.DB
	Sched        *gorm.DB
	Mode         string
	SeasonBoosts SeasonBoostSource
	Longitude    func(ctx context.Context) (float64, error)
	// Site is the observatory, for the sky a sub taken now is under; without it the expected score comes
	// from tonight's recent subs only.
	Site func(ctx context.Context) (sky.Site, error)
	Now  func() time.Time
	Log  *slog.Logger
	// MinScore is the stacker's score cut, a fraction of the target's best score; 0 publishes no score cut.
	MinScore float64

	commitOnce sync.Once
	commitGate chan struct{}
	mu         sync.Mutex
	outcome    string
	lon        *float64
	known      *sky.Site
	pass       *PassInputs
	passAt     time.Time
}

func (p *Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now().UTC()
}

func (p *Publisher) longitude(ctx context.Context) *float64 {
	p.mu.Lock()
	lon := p.lon
	p.mu.Unlock()
	if lon != nil || p.Longitude == nil {
		return lon
	}
	v, err := p.Longitude(ctx)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	p.lon = &v
	p.mu.Unlock()
	return &v
}

func (p *Publisher) site(ctx context.Context) *sky.Site {
	p.mu.Lock()
	site := p.known
	p.mu.Unlock()
	if site != nil || p.Site == nil {
		return site
	}
	v, err := p.Site(ctx)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	p.known = &v
	p.mu.Unlock()
	return &v
}

func (p *Publisher) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func (p *Publisher) note(outcome string, warn bool, msg string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.outcome == outcome {
		return
	}
	p.outcome = outcome
	if warn {
		p.logger().Warn(msg, args...)
	} else {
		p.logger().Info(msg, args...)
	}
}

type PublishSummary struct {
	Rows    int
	Changed int
	Skipped string
}

const (
	SkipOff           = "off"
	SkipNoScheduler   = "no scheduler database"
	SkipNoGoalTable   = "no " + GoalTable + " table"
	SkipNoProgress    = "no " + ProgressTable + " table"
	SkipNoGoals       = "no goal names a known target"
	SkipNoProgressYet = "no progress for any goal target"
	SkipUnchanged     = "unchanged"
)

func (p *Publisher) skip(sum PublishSummary, reason string, warn bool, msg string, args ...any) PublishSummary {
	sum.Skipped = reason
	p.note(reason, warn, msg, append([]any{"reason", reason, "mode", p.Mode}, args...)...)
	return sum
}

func (p *Publisher) Publish(ctx context.Context) (PublishSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, progressPublishTimeout)
	defer cancel()
	var sum PublishSummary
	if p.Mode != PublishOn && p.Mode != PublishDryRun {
		return p.skip(sum, SkipOff, false, "Goal progress is not published"), nil
	}
	if p.Sched == nil {
		return p.skip(sum, SkipNoScheduler, true, "Goal progress is not published"), nil
	}
	rows, ok, err := loadGoalRows(ctx, p.Sched)
	if err != nil {
		return sum, err
	}
	if !ok {
		return p.skip(sum, SkipNoGoalTable, true, "Scheduler database table is missing; goal progress is not published", "table", GoalTable), nil
	}
	hasProgress, err := tables.Has(ctx, p.Sched, ProgressTable)
	if err != nil {
		return sum, err
	}
	if !hasProgress {
		return p.skip(sum, SkipNoProgress, true, "Scheduler database table is missing; goal progress is not published", "table", ProgressTable), nil
	}
	tm, err := loadTargetMap(ctx, p.App, p.Sched)
	if err != nil {
		return sum, err
	}
	filters, err := loadPlanFilters(ctx, p.Sched, tm)
	if err != nil {
		return sum, err
	}
	byGUID := goalsByTarget(rows, tm)
	if len(byGUID) == 0 {
		return p.skip(sum, SkipNoGoals, len(rows) > 0, "No goal progress to publish",
			"goal_rows", len(rows), "known_targets", len(tm.known), "linked_objects", len(tm.guids)), nil
	}
	withReadiness, err := HasReadinessColumns(ctx, p.Sched)
	if err != nil {
		return sum, err
	}
	withSignals, err := HasSignalColumns(ctx, p.Sched)
	if err != nil {
		return sum, err
	}
	sig, withPass, pass, err := p.signalsAndPass(ctx, withSignals)
	if err != nil {
		return sum, err
	}
	var site *sky.Site
	if withPass {
		site = p.site(ctx)
	}
	unlock, err := p.lockCommit(ctx)
	if err != nil {
		return sum, err
	}
	defer unlock()
	// Read readiness counts and previous scheduler rows inside the same gate
	// as the write. A waiting row (even one with no measurement) must not
	// reintroduce a sub count cleared by a concurrent master change.
	have, want, err := p.buildProgressRows(ctx, byGUID, tm, filters, withReadiness)
	if err != nil {
		return sum, err
	}
	if len(want) == 0 {
		return p.skip(sum, SkipNoProgressYet, false, "No goal progress to publish",
			"goal_rows", len(rows), "goal_targets", len(byGUID), "readiness_columns", withReadiness), nil
	}
	current, err := p.currentMasters(ctx, want)
	if err != nil {
		return sum, err
	}
	for _, w := range want {
		w = w.revalidate(current, withReadiness)
		sum.Rows++
		if withSignals {
			sig.apply(&w.row)
		}
		if withPass {
			var pos *[2]float64
			if c, ok := tm.pos[w.row.TargetGUID]; ok && !w.body {
				pos = &c
			}
			w.row.setPass(pass, tm.objects[w.row.TargetGUID], pos, site, p.now(), p.MinScore)
		}
		if old, ok := have[progressKey{w.row.TargetGUID, w.row.Filter}]; ok && old.same(w.row, withSignals, withReadiness, withPass) {
			continue
		}
		sum.Changed++
		if p.Mode == PublishDryRun {
			slog.Info("Would publish goal progress (dry run)", "object", w.prog.Object, "filter", w.row.Filter, "target_guid", w.row.TargetGUID,
				"kind", w.prog.Kind, "goal", w.prog.Goal, "achieved", w.prog.Achieved, "progress", w.prog.Progress,
				"hours_needed", w.prog.HoursNeeded, "gain_per_hour_pct", w.prog.GainPerHourPct, "done", w.prog.Done,
				"score_cut", w.row.ScoreCut, "expected_score", w.row.ExpectedScore)
			continue
		}
		if err := p.upsert(ctx, w.row, withSignals, withReadiness, withPass); err != nil {
			return sum, err
		}
	}
	if sum.Changed == 0 {
		return p.skip(sum, SkipUnchanged, false, "Goal progress unchanged; nothing to publish", "rows", sum.Rows), nil
	}
	p.mu.Lock()
	p.outcome = ""
	p.mu.Unlock()
	if p.Mode == PublishOn {
		p.logger().Info("Published goal progress", "rows", sum.Rows, "changed", sum.Changed, "readiness_columns", withReadiness, "signal_columns", withSignals, "pass_columns", withPass)
	}
	return sum, nil
}

// signalsAndPass loads the night signals when the table has their columns, and the pass inputs when it
// has those too.
func (p *Publisher) signalsAndPass(ctx context.Context, withSignals bool) (Signals, bool, PassInputs, error) {
	if !withSignals {
		return Signals{}, false, PassInputs{}, nil
	}
	sig, err := p.signals(ctx)
	if err != nil {
		return sig, false, PassInputs{}, err
	}
	withPass, err := HasPassColumns(ctx, p.Sched)
	if err != nil || !withPass {
		return sig, false, PassInputs{}, err
	}
	pass, err := p.passInputs(ctx, p.now())
	if err != nil {
		p.logger().Warn("Could not load the sub scores for the score cut and expected score; publishing goal progress without them", "error", err)
		return sig, false, PassInputs{}, nil
	}
	return sig, true, pass, nil
}

type progressKey struct{ guid, filter string }

type wantedProgress struct {
	row    progressRow
	prog   Progress
	body   bool
	master *app.GoalMeasurement
}

func goalsByTarget(rows []goalRow, tm targetMap) map[string]map[string]goalRow {
	out := map[string]map[string]goalRow{}
	for _, r := range rows {
		if len(tm.objects[r.TargetGUID]) == 0 && !tm.known[r.TargetGUID] {
			continue
		}
		if out[r.TargetGUID] == nil {
			out[r.TargetGUID] = map[string]goalRow{}
		}
		f := frameheader.NormalizeFilter(r.Filter)
		if cur, seen := out[r.TargetGUID][f]; !seen || newer(r.UpdatedAt.t, cur.UpdatedAt.t) {
			out[r.TargetGUID][f] = r
		}
	}
	return out
}

func (p *Publisher) buildProgressRows(ctx context.Context, byGUID map[string]map[string]goalRow, tm targetMap, filters map[Key]string, readiness bool) (map[progressKey]progressRow, []wantedProgress, error) {
	have, err := p.existing(ctx)
	if err != nil {
		return nil, nil, err
	}
	want, err := p.progressRows(ctx, byGUID, tm, filters, have, readiness)
	return have, want, err
}

func (p *Publisher) progressRows(ctx context.Context, byGUID map[string]map[string]goalRow, tm targetMap, filters map[Key]string, have map[progressKey]progressRow, readiness bool) ([]wantedProgress, error) {
	guids := make([]string, 0, len(byGUID))
	var objects []string
	for g := range byGUID {
		guids = append(guids, g)
		objects = append(objects, tm.objects[g]...)
	}
	sort.Strings(guids)
	var ms []app.GoalMeasurement
	if len(objects) > 0 {
		if err := CurrentMeasurements(p.App.WithContext(ctx)).Where("object IN ?", objects).Order("object, filter").Find(&ms).Error; err != nil {
			return nil, fmt.Errorf("load goal measurements: %w", err)
		}
	}
	subs := map[Key]int{}
	past := make(map[Key]bool)
	if readiness && len(objects) != 0 {
		var prior []Key
		if err := p.App.WithContext(ctx).Model(&app.GoalMeasurement{}).Select("object", "filter").
			Where("object IN ? AND (error IS NULL OR was_measured = ?)", objects, true).Find(&prior).Error; err != nil {
			return nil, fmt.Errorf("load previous measurements: %w", err)
		}
		for _, k := range prior {
			past[k] = true
		}
		var err error
		if subs, err = publishedSubs(ctx, p.App, objects); err != nil {
			return nil, err
		}
	}
	bodyIn, err := LoadBodyInputs(ctx, p.App, p.Sched, p.now(), p.longitude(ctx))
	if err != nil {
		p.logger().Warn("Could not load the moving-body targets; publishing them like fixed targets", "error", err)
	}
	var out []wantedProgress
	for _, guid := range guids {
		objs := tm.objects[guid]
		if kind, ok := bodyIn.KindOf(append([]string{tm.names[guid]}, objs...)...); ok {
			for _, w := range p.bodyRows(guid, kind, objs, byGUID[guid], filters, bodyIn, readiness) {
				w.body = true
				out = append(out, w)
			}
			continue
		}
		measured, failed := map[string]app.GoalMeasurement{}, map[string]app.GoalMeasurement{}
		for _, m := range ms {
			if !slices.Contains(objs, m.Object) {
				continue
			}
			if m.Error != nil {
				if cur, ok := failed[m.Filter]; !ok || m.Subs > cur.Subs {
					failed[m.Filter] = m
				}
				continue
			}
			if cur, ok := measured[m.Filter]; !ok || m.EffectiveHours > cur.EffectiveHours {
				measured[m.Filter] = m
			}
		}
		for _, f := range sortedKeys(measured) {
			m := measured[f]
			g := DefaultGoal(f)
			g.TargetGUID = guid
			tsFilter := f
			if r, ok := byGUID[guid][f]; ok {
				g = r.goal(f)
				tsFilter = r.Filter
			} else if tf, ok := filters[Key{Object: m.Object, Filter: f}]; ok {
				tsFilter = tf
			}
			m.TargetGUID = guid
			prog := Evaluate(m, g)
			row := toRow(guid, tsFilter, prog, m.Depth)
			if readiness {
				row.setReadiness(Ready(&m, &prog, m.SubsTotal))
			}
			out = append(out, wantedProgress{row: row, prog: prog, master: &m})
		}
		out = append(out, waitingRows(guid, objs, byGUID[guid], measured, failed, have, subs, past, readiness)...)
	}
	return out, nil
}

func waitingRows(guid string, objects []string, targetGoals map[string]goalRow, measured, failed map[string]app.GoalMeasurement,
	have map[progressKey]progressRow, subs map[Key]int, past map[Key]bool, readiness bool,
) []wantedProgress {
	waiting := make(map[string]goalRow)
	for f, g := range targetGoals {
		if _, ok := measured[f]; ok {
			continue
		}
		if _, published := have[progressKey{guid, g.Filter}]; readiness || published {
			waiting[g.Filter] = g
		}
	}
	// Clear rows previously published for default-goal filters too. Older
	// schemas don't carry readiness, but their measured fields must be cleared.
	for k := range have {
		if k.guid != guid {
			continue
		}
		f := frameheader.NormalizeFilter(k.filter)
		if _, current := measured[f]; current {
			continue
		}
		if _, exists := waiting[k.filter]; !exists {
			waiting[k.filter] = targetGoals[f]
			g := waiting[k.filter]
			g.Filter = k.filter
			waiting[k.filter] = g
		}
	}
	out := make([]wantedProgress, 0, len(waiting))
	for _, raw := range sortedKeys(waiting) {
		f := frameheader.NormalizeFilter(raw)
		var mp *app.GoalMeasurement
		if fm, ok := failed[f]; ok {
			mp = &fm
		}
		row, prog := waitingRow(guid, waiting[raw], f, mp)
		if readiness {
			n := stackSubs(subs, objects, f)
			row.setReadiness(Ready(mp, nil, n))
			if mp == nil && n >= MinSubs && slices.ContainsFunc(objects, func(o string) bool { return past[Key{o, f}] }) {
				row.awaitMeasurement(&n)
			}
		}
		out = append(out, wantedProgress{row: row, prog: prog, master: mp})
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func stackSubs(subs map[Key]int, objects []string, filter string) int {
	n := 0
	for _, o := range objects {
		n = max(n, subs[Key{Object: o, Filter: filter}])
	}
	return n
}

func waitingRow(guid string, r goalRow, filter string, m *app.GoalMeasurement) (progressRow, Progress) {
	g := r.goal(filter)
	prog := Progress{Filter: filter, TargetGUID: guid, Kind: g.Kind, Goal: g.SNR}
	kind := kindSNR
	if g.Kind == KindDepth {
		kind, prog.Goal = kindDepth, g.Depth
	}
	row := progressRow{TargetGUID: guid, Filter: r.Filter, Kind: kind, GoalValue: ptr(prog.Goal)}
	if m != nil {
		prog.Object = m.Object
		at := m.MeasuredAt.UTC()
		row.MeasuredAt = &at
		prog.MeasuredAt = at
	}
	return row, prog
}

func (p *Publisher) existing(ctx context.Context) (map[progressKey]progressRow, error) {
	var rows []progressRow
	if err := p.Sched.WithContext(ctx).Table(ProgressTable).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load goal progress: %w", err)
	}
	out := make(map[progressKey]progressRow, len(rows))
	for _, r := range rows {
		out[progressKey{r.TargetGUID, r.Filter}] = r
	}
	return out, nil
}

func (p *Publisher) upsert(ctx context.Context, r progressRow, signals, readiness, pass bool) error {
	values := r.measurementFields()
	values["kind"], values["goal_value"] = r.Kind, r.GoalValue
	if signals {
		values[ColumnNightQuality] = r.NightQuality
		values[ColumnNightQualityAt] = r.NightQualityAt
		values[ColumnSeasonBoost] = r.SeasonBoost
	}
	if readiness {
		values[ColumnState] = r.State
		values[ColumnReason] = r.Reason
		values[ColumnStackSubs] = r.StackSubs
		values[ColumnMinSubs] = r.MinSubs
		values[ColumnSubLimit] = r.SubLimit
	}
	if pass {
		values[ColumnScoreCut] = r.ScoreCut
		values[ColumnExpectedScore] = r.ExpectedScore
	}
	row := map[string]any{"target_guid": r.TargetGUID, "filter": r.Filter}
	for k, v := range values {
		row[k] = v
	}
	if err := p.Sched.WithContext(ctx).Table(ProgressTable).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "target_guid"}, {Name: "filter"}},
		DoUpdates: clause.Assignments(values),
	}).Create(row).Error; err != nil {
		return fmt.Errorf("publish goal progress for %s %s: %w", r.TargetGUID, r.Filter, err)
	}
	return nil
}
