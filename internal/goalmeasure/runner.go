package goalmeasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/bodies"
	"github.com/USA-RedDragon/astro-stacker/internal/frameheader"
	"github.com/USA-RedDragon/astro-stacker/internal/goals"
	"github.com/USA-RedDragon/astro-stacker/internal/imagedata"
	"github.com/USA-RedDragon/astro-stacker/internal/sky"
	"github.com/USA-RedDragon/astro-stacker/internal/skybright"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/USA-RedDragon/astro-stacker/internal/trigger"
	"github.com/minio/minio-go/v7"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	SkyRevision    = 1
	failureBackoff = 6 * time.Hour
	idlePoll       = 2 * time.Second
	publishEvery   = 10 * time.Minute
	DefaultWorkers = 3
	// MeasureQuiet and MeasureMaxWait debounce master updates into one
	// measurement pass; PublishQuiet, PublishMaxWait and PublishMinGap
	// debounce new measurements and master updates into one goal progress
	// publish. Keep the gaps short: measuring a large, actively growing
	// master can already take most of the interval between its updates.
	MeasureQuiet   = 2 * time.Second
	MeasureMaxWait = 10 * time.Second
	PublishQuiet   = time.Second
	PublishMaxWait = 5 * time.Second
	PublishMinGap  = 5 * time.Second
	columnObject   = "object"
	columnFilter   = "filter"
)

type ObjectGetter interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

type MinioGetter struct {
	Client *minio.Client
	Bucket string
}

func (m MinioGetter) Get(ctx context.Context, key string) ([]byte, error) {
	o, err := m.Client.GetObject(ctx, m.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	return io.ReadAll(o)
}

type Options struct {
	Interval     time.Duration
	MaxSubs      int
	Publish      string
	Saturation   float32
	SeasonBoosts goals.SeasonBoostSource
	Workers      int
	Busy         func() bool
	Longitude    func(ctx context.Context) (float64, error)
	// Site is the observatory, for the sky a sub taken now is under in the published expected score.
	Site func(ctx context.Context) (sky.Site, error)
	// MinScore is the stacker's score cut, published with goal progress so the plugin can tell whether a
	// sub would pass it.
	MinScore float64
	// OnMeasured, if set, hears of each measurement saved.
	OnMeasured func(object, filter string)
}

type Runner struct {
	db       *gorm.DB
	sched    *gorm.DB
	objects  ObjectGetter
	stars    StarFetcher
	XP       XPFetcher
	opts     Options
	pub      *goals.Publisher
	now      func() time.Time
	poll     time.Duration
	pubEvery time.Duration
	measure  *trigger.Debouncer
	pubKick  *trigger.Debouncer

	drain     chan struct{}
	drainOnce sync.Once

	mu        sync.Mutex
	failed    map[int]failedMaster
	live      goals.BackfillLive
	finished  []time.Time
	urgent    map[goals.Key]struct{}
	active    map[goals.Key]context.CancelFunc
	passMu    sync.Mutex
	publishMu sync.Mutex
}

type failedMaster struct {
	revision string
	until    time.Time
}

var errSuperseded = errors.New("goal measurement master superseded")

func New(db, sched *gorm.DB, objects ObjectGetter, stars StarFetcher, opts Options) *Runner {
	if opts.Interval <= 0 {
		opts.Interval = 30 * time.Minute
	}
	if opts.Saturation <= 0 {
		opts.Saturation = goals.DefaultSaturation
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	return &Runner{db: db, sched: sched, objects: objects, stars: stars, opts: opts,
		pub: &goals.Publisher{App: db, Sched: sched, Mode: opts.Publish, SeasonBoosts: opts.SeasonBoosts, Longitude: opts.Longitude, Site: opts.Site, MinScore: opts.MinScore},
		now: func() time.Time { return time.Now().UTC() }, poll: idlePoll, pubEvery: publishEvery,
		measure: &trigger.Debouncer{Quiet: MeasureQuiet, MaxWait: MeasureMaxWait},
		pubKick: &trigger.Debouncer{Quiet: PublishQuiet, MaxWait: PublishMaxWait, MinGap: PublishMinGap},
		drain:   make(chan struct{}), failed: map[int]failedMaster{},
		live: goals.BackfillLive{State: goals.BackfillIdle, Workers: opts.Workers}, active: make(map[goals.Key]context.CancelFunc)}
}

func (r *Runner) Live() goals.BackfillLive {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.live
	cut := r.now().Add(-time.Hour)
	n := 0
	for _, t := range r.finished {
		if t.After(cut) {
			n++
		}
	}
	out.LastHour = n
	if out.PassStarted != nil && n > 0 {
		span := math.Min(r.now().Sub(*out.PassStarted).Hours(), 1)
		if span > 0 {
			out.PerHour = float64(n) / math.Max(span, 5.0/60)
		}
	}
	return out
}

func (r *Runner) setState(state string) {
	r.mu.Lock()
	r.live.State = state
	r.mu.Unlock()
}

func (r *Runner) busy() bool {
	return r.opts.Busy != nil && r.opts.Busy()
}

func (r *Runner) waitIdle(ctx context.Context) error {
	if !r.busy() {
		return nil
	}
	r.setState(goals.BackfillPaused)
	defer r.setState(goals.BackfillRunning)
	for r.busy() {
		if r.stopping(ctx) {
			return context.Canceled
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.drain:
			return context.Canceled
		case <-time.After(r.poll):
		}
	}
	return nil
}

func (r *Runner) Drain() { r.drainOnce.Do(func() { close(r.drain) }) }

func (r *Runner) stopping(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	select {
	case <-r.drain:
		return true
	default:
		return false
	}
}

// Run measures what is due at start, then soon after each Kick, and every
// Interval as a backstop, until ctx ends or Drain is called. Goal progress
// is published soon after each measurement or Kick, and every
// publishEvery as a backstop.
func (r *Runner) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-r.drain:
			cancel()
		case <-ctx.Done():
		}
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { r.pubKick.Run(ctx, r.pubEvery, func(ctx context.Context, _ []string) { r.publish(ctx) }) })
	r.measure.Run(ctx, r.opts.Interval, func(ctx context.Context, keys []string) {
		if r.stopping(ctx) {
			return
		}
		if err := r.Pass(ctx, keysOf(keys)...); err != nil && ctx.Err() == nil {
			slog.Error("Goal measurement pass failed", "error", err)
		}
	})
}

// Kick asks for a measurement pass soon, measuring the given master first
// if it is due, and for goal progress to be published soon, as when a
// master was updated. With no object it covers every master, as when goals
// changed.
func (r *Runner) Kick(object, filter string) {
	if object == "" {
		r.measure.Kick()
	} else {
		r.mu.Lock()
		if r.urgent == nil {
			r.urgent = make(map[goals.Key]struct{})
		}
		r.urgent[goals.Key{Object: object, Filter: filter}] = struct{}{}
		r.mu.Unlock()
		r.measure.Kick(object + keySep + filter)
	}
	r.pubKick.Kick()
}

// KickPublish asks for goal progress to be published soon, as when a
// moving target's night was measured or new lights change a projection.
func (r *Runner) KickPublish() { r.pubKick.Kick() }

const keySep = "\x00"

// keysOf turns Debouncer keys made by Kick back into goal keys.
func keysOf(keys []string) []goals.Key {
	out := make([]goals.Key, 0, len(keys))
	for _, k := range keys {
		if object, filter, ok := strings.Cut(k, keySep); ok {
			out = append(out, goals.Key{Object: object, Filter: filter})
		}
	}
	return out
}

// Pass measures every master that is due, those of first ahead of the rest.
func (r *Runner) Pass(ctx context.Context, first ...goals.Key) error {
	if !r.passMu.TryLock() {
		r.measure.Kick()
		return nil
	}
	defer r.passMu.Unlock()
	if err := r.refitStored(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("Could not refit stored goal measurements", "error", err)
	}
	goalsByKey, guids, err := r.loadGoals(ctx)
	if err != nil {
		return err
	}
	todo, fresh, err := r.due(ctx, goalsByKey)
	if err != nil {
		return err
	}
	todo = urgentFirst(todo, append(first, r.takeUrgent()...))
	started := r.now()
	r.mu.Lock()
	r.live.State, r.live.Queued, r.live.QueuedNew, r.live.DoneInPass, r.live.PassStarted = goals.BackfillRunning, len(todo), fresh, 0, &started
	r.mu.Unlock()
	defer r.setState(goals.BackfillIdle)
	if len(todo) > 0 {
		slog.Info("Goal measurement pass", "due", len(todo), "never_measured", fresh, "workers", r.opts.Workers)
	}
	jobs := make(chan app.Stack)
	var wg sync.WaitGroup
	for range r.opts.Workers {
		wg.Go(func() {
			for s := range jobs {
				r.measureOne(ctx, s, goalsByKey, guids)
			}
		})
	}
	sent := map[goals.Key]bool{}
	for queue := todo; len(queue) > 0; {
		if r.stopping(ctx) || r.waitIdle(ctx) != nil {
			break
		}
		if urgent := r.takeUrgent(); len(urgent) > 0 {
			queue = r.withUrgent(ctx, queue, urgent, goalsByKey, sent)
		}
		s := queue[0]
		queue = queue[1:]
		sent[goals.Key{Object: s.Object, Filter: s.Filter}] = true
		select {
		case jobs <- s:
		case <-ctx.Done():
		case <-r.drain:
		}
	}
	close(jobs)
	wg.Wait()
	if r.stopping(ctx) {
		return ctx.Err()
	}
	r.pubKick.Kick()
	return nil
}

// takeUrgent returns and forgets the masters kicked since it was last
// called.
func (r *Runner) takeUrgent() []goals.Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.urgent) == 0 {
		return nil
	}
	out := make([]goals.Key, 0, len(r.urgent))
	for k := range r.urgent {
		out = append(out, k)
	}
	clear(r.urgent)
	return out
}

// withUrgent puts the masters of urgent that are due and not yet sent at
// the front of queue, so a master updated during a long pass is measured
// next instead of after the rest.
func (r *Runner) withUrgent(ctx context.Context, queue []app.Stack, urgent []goals.Key, goalsByKey map[goals.Key]goals.Goal, sent map[goals.Key]bool) []app.Stack {
	due, _, err := r.due(ctx, goalsByKey)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("Could not check updated masters for goal measurement", "error", err)
		}
		return queue
	}
	var front []app.Stack
	for _, s := range due {
		k := goals.Key{Object: s.Object, Filter: s.Filter}
		if !sent[k] && slices.Contains(urgent, k) {
			front = append(front, s)
		}
	}
	if len(front) == 0 {
		return queue
	}
	sort.SliceStable(front, func(i, j int) bool { return front[i].UpdatedAt.After(front[j].UpdatedAt) })
	out := make([]app.Stack, 0, len(front)+len(queue))
	out = append(out, front...)
	added := len(front)
	for _, s := range queue {
		if slices.ContainsFunc(front, func(f app.Stack) bool { return f.Object == s.Object && f.Filter == s.Filter }) {
			added--
			continue
		}
		out = append(out, s)
	}
	r.mu.Lock()
	r.live.Queued += added
	r.mu.Unlock()
	return out
}

// urgentFirst moves the stacks of first to the front, keeping the order
// otherwise.
func urgentFirst(todo []app.Stack, first []goals.Key) []app.Stack {
	if len(first) == 0 {
		return todo
	}
	out := make([]app.Stack, 0, len(todo))
	var rest []app.Stack
	for _, s := range todo {
		if slices.Contains(first, goals.Key{Object: s.Object, Filter: s.Filter}) {
			out = append(out, s)
		} else {
			rest = append(rest, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return append(out, rest...)
}

func (r *Runner) measureOne(ctx context.Context, queued app.Stack, goalsByKey map[goals.Key]goals.Goal, guids map[string]string) {
	if r.stopping(ctx) {
		return
	}
	key := goals.Key{Object: queued.Object, Filter: queued.Filter}
	ctx, done := r.trackMeasurement(ctx, key)
	defer done()
	// A queued master can change multiple times while the worker is busy.
	// Read its latest published revision before any image I/O.
	var s app.Stack
	err := r.db.WithContext(ctx).Where("object = ? AND filter = ? AND subs > 0 AND needs_rebuild IS NOT TRUE AND goal_inputs_dirty IS NOT TRUE", queued.Object, queued.Filter).Take(&s).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) && ctx.Err() == nil {
			slog.Warn("Could not reload master for goal measurement", "object", queued.Object, "filter", queued.Filter, "error", err)
		}
		return
	}
	r.mu.Lock()
	failure, failed := r.failed[s.ID]
	r.mu.Unlock()
	if failed && failure.revision == s.MasterRevision && r.now().Before(failure.until) {
		return
	}
	var region []goals.Point
	if g, ok := goalsByKey[goals.Key{Object: s.Object, Filter: s.Filter}]; ok {
		region = g.Region
	}
	err = r.MeasureStack(ctx, s, region, guids[s.Object])
	if errors.Is(err, errSuperseded) {
		r.Kick(s.Object, s.Filter)
		return
	}
	if err != nil && ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	if err != nil {
		r.failed[s.ID] = failedMaster{revision: s.MasterRevision, until: r.now().Add(failureBackoff)}
	} else {
		delete(r.failed, s.ID)
	}
	r.live.DoneInPass++
	r.finished = append(r.finished, r.now())
	if cut := r.now().Add(-time.Hour); len(r.finished) > 0 && r.finished[0].Before(cut) {
		i := sort.Search(len(r.finished), func(i int) bool { return !r.finished[i].Before(cut) })
		r.finished = r.finished[i:]
	}
	r.mu.Unlock()
	if err != nil {
		slog.Warn("Could not measure goal progress", "object", s.Object, "filter", s.Filter, "error", err)
		return
	}
	r.pubKick.Kick()
	if r.opts.OnMeasured != nil {
		r.opts.OnMeasured(s.Object, s.Filter)
	}
}

func (r *Runner) trackMeasurement(ctx context.Context, key goals.Key) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.active[key] = cancel
	r.mu.Unlock()
	return ctx, func() {
		cancel()
		r.mu.Lock()
		delete(r.active, key)
		r.mu.Unlock()
	}
}

func (r *Runner) publish(ctx context.Context) {
	if _, err := r.Publish(ctx); err != nil && ctx.Err() == nil {
		slog.Error("Publishing goal progress failed", "error", err)
	}
}

func (r *Runner) Publish(ctx context.Context) (goals.PublishSummary, error) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	return r.pub.Publish(ctx)
}

// MasterChange serializes a material master write with scheduler publication.
func (r *Runner) MasterChange(ctx context.Context, object, filter string, change func() error) error {
	return r.pub.MasterChange(ctx, object, filter, func() error {
		r.mu.Lock()
		for key, cancel := range r.active {
			if key.Object == object && (filter == "" || key.Filter == filter) {
				cancel()
			}
		}
		r.mu.Unlock()
		return change()
	})
}

func (r *Runner) loadGoals(ctx context.Context) (map[goals.Key]goals.Goal, map[string]string, error) {
	if r.sched == nil {
		return nil, nil, nil
	}
	gs, _, err := goals.LoadGoals(ctx, r.db, r.sched)
	if err != nil {
		return nil, nil, fmt.Errorf("load goals from the scheduler database: %w", err)
	}
	guids, err := goals.ObjectGUIDs(ctx, r.db, r.sched)
	if err != nil {
		return nil, nil, fmt.Errorf("map objects to Target Scheduler targets: %w", err)
	}
	return gs, guids, nil
}

func needsMeasurement(s app.Stack, m *app.GoalMeasurement, regionHash string, hasMask bool) bool {
	switch {
	case m == nil:
		return true
	case m.StackID != s.ID || m.MasterRevision == "" || m.MasterRevision != s.MasterRevision || m.SubsTotal != s.Subs:
		return true
	case m.MethodRevision != goals.MethodRevision:
		return true
	case m.RegionHash != regionHash:
		return true
	case m.Error == nil && !hasMask:
		return true
	case m.SkyRev < SkyRevision && m.ZeroPoint != nil && m.DepthSystem != goals.SystemXPAB && skybright.Broadband(s.Filter):
		return true
	}
	return false
}

func remeasureTier(m *app.GoalMeasurement, regionHash string) int {
	switch {
	case m == nil:
		return 0
	case m.MethodRevision != goals.MethodRevision, m.RegionHash != regionHash:
		return 1
	}
	return 2
}

func (r *Runner) due(ctx context.Context, goalsByKey map[goals.Key]goals.Goal) ([]app.Stack, int, error) {
	var stacks []app.Stack
	if err := r.db.WithContext(ctx).Where("subs > 0 AND needs_rebuild IS NOT TRUE AND goal_inputs_dirty IS NOT TRUE").Order("id").Find(&stacks).Error; err != nil {
		return nil, 0, fmt.Errorf("load stacks: %w", err)
	}
	var ms []app.GoalMeasurement
	if err := r.db.WithContext(ctx).Find(&ms).Error; err != nil {
		return nil, 0, fmt.Errorf("load goal measurements: %w", err)
	}
	byKey := make(map[goals.Key]*app.GoalMeasurement, len(ms))
	for i := range ms {
		byKey[goals.Key{Object: ms[i].Object, Filter: ms[i].Filter}] = &ms[i]
	}
	var maskKeys []goals.Key
	if err := goals.CurrentMasks(r.db.WithContext(ctx)).Select(columnObject, columnFilter).Scan(&maskKeys).Error; err != nil {
		return nil, 0, fmt.Errorf("load goal masks: %w", err)
	}
	masked := make(map[goals.Key]bool, len(maskKeys))
	for _, k := range maskKeys {
		masked[k] = true
	}
	type item struct {
		s    app.Stack
		tier int
		at   time.Time
	}
	var stored map[string]bodies.Target
	if r.sched != nil {
		var err error
		if stored, err = bodies.TargetsByName(ctx, r.sched); err != nil {
			slog.Warn("Could not load the moving-body targets; measuring every stack", "error", err)
		}
	}
	var todo []item
	fresh := 0
	for _, s := range stacks {
		if _, ok := bodies.OwnBody(stored, s.Object); ok {
			continue
		}
		k := goals.Key{Object: s.Object, Filter: s.Filter}
		m := byKey[k]
		hash := goals.RegionHash(goalsByKey[k].Region)
		if !needsMeasurement(s, m, hash, masked[k]) {
			continue
		}
		var at time.Time
		if m != nil {
			at = m.MeasuredAt
		} else {
			fresh++
		}
		todo = append(todo, item{s, remeasureTier(m, hash), at})
	}
	sort.SliceStable(todo, func(i, j int) bool {
		if todo[i].tier != todo[j].tier {
			return todo[i].tier < todo[j].tier
		}
		return todo[i].at.Before(todo[j].at)
	})
	out := make([]app.Stack, len(todo))
	for i, t := range todo {
		out[i] = t.s
	}
	return out, fresh, nil
}

type subRow struct {
	ID            int
	Score         float64
	Weight        float64
	Exposure      float64
	RegisteredKey string
	Gain          *float64
	FrameID       int
	DateObs       *time.Time
	Night         *time.Time
}

func gainScales(s string) map[float64]float64 {
	if s == "" {
		return nil
	}
	var m map[string]float64
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	out := make(map[float64]float64, len(m))
	for k, v := range m {
		if g, err := strconv.ParseFloat(k, 64); err == nil && v > 0 {
			out[g] = v
		}
	}
	return out
}

func (r *Runner) loadSubs(ctx context.Context, stack app.Stack) ([]subRow, error) {
	var rows []subRow
	if err := r.db.WithContext(ctx).Table("stack_frames sf").
		Select("sf.id, sf.score, sf.weight, sf.exposure, sf.registered_key, f.gain, f.id AS frame_id, f.date_obs, f.night").
		Joins("JOIN frames f ON f.id = sf.frame_id").
		Where("sf.stack_id = ? AND sf.status = ? AND sf.registered_key IS NOT NULL AND sf.weight > 0 AND sf.exposure > 0",
			stack.ID, app.StackStatusAdded).
		Order("sf.id").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load subs: %w", err)
	}
	return rows, nil
}

func (r *Runner) MeasureStack(ctx context.Context, stack app.Stack, region []goals.Point, guid string) error {
	if stack.NeedsRebuild || stack.GoalInputsDirty {
		return errSuperseded
	}
	start := time.Now()
	rows, err := r.loadSubs(ctx, stack)
	if err != nil {
		return err
	}
	if len(rows) != stack.Subs {
		return fmt.Errorf("master has %d published subs but %d measurable inputs", stack.Subs, len(rows))
	}
	seed := goals.Seed(stack.Object, stack.Filter)
	pick := goals.Subset(len(rows), r.opts.MaxSubs, seed)
	scales := gainScales(stack.GainScales)
	subs := make([]goals.Sub, len(pick))
	used := make([]subRow, len(pick))
	for i, j := range pick {
		row := rows[j]
		exp := row.Exposure
		if row.Gain != nil {
			if s, ok := scales[*row.Gain]; ok {
				exp *= s
			}
		}
		subs[i] = goals.Sub{Exposure: exp, Weight: row.Weight, Effective: row.Score * row.Exposure}
		used[i] = row
	}
	totalHours := stack.EffectiveSeconds / 3600
	m := app.GoalMeasurement{
		Object: stack.Object, Filter: stack.Filter, TargetGUID: guid, MethodRevision: goals.MethodRevision,
		StackID: stack.ID, MasterRevision: stack.MasterRevision,
		Subs: len(pick), SubsTotal: len(rows), EffectiveHours: totalHours, RegionHash: goals.RegionHash(region),
		MeasuredAt: r.now(),
	}
	meas, err := goals.NewMeasurer(stack.Width, stack.Height, subs, goals.Options{Seed: seed, Region: region})
	if errors.Is(err, goals.ErrInsufficientData) {
		msg := goals.ErrInsufficientData.Error()
		m.Error = &msg
		m.Seconds = time.Since(start).Seconds()
		if err := r.save(ctx, m, nil, nil); err != nil {
			return err
		}
		slog.Info("Goal measurement", "object", stack.Object, columnFilter, stack.Filter, "subs", len(rows), "result", msg)
		return nil
	}
	if err != nil {
		return err
	}
	skyRates := make([]float64, len(used))
	if err := r.stream(ctx, stack, used, subs, meas, skyRates); err != nil {
		return err
	}
	res, err := meas.Finish(totalHours)
	if err != nil {
		return err
	}
	pts, err := json.Marshal(res.Points)
	if err != nil {
		return err
	}
	m.Levels, m.Sky, m.Signal = res.Levels, res.Sky, res.Signal
	m.NoiseA, m.NoiseB, m.NoiseNow, m.SNR = res.NoiseA, res.NoiseB, res.NoiseNow, res.SNR
	m.GainPerHourPct, m.HeldOutErrPct = res.GainPerHourPct, res.HeldOutErrPct
	m.LowConfidence, m.LowReason = res.LowConfidence, res.LowReason
	m.BandFraction, m.NebFraction, m.NoiseMask = res.BandFraction, res.NebFraction, res.NoiseMask
	m.Points = string(pts)
	mask, err := maskRecord(stack, res, m)
	if err != nil {
		return err
	}
	r.depth(ctx, stack, res, &m)
	m.SkyRev = SkyRevision
	m.Seconds = time.Since(start).Seconds()
	if err := r.save(ctx, m, mask, skySamples(m, used, skyRates)); err != nil {
		return err
	}
	args := []any{"object", stack.Object, columnFilter, stack.Filter, "subs", m.Subs, "subs_total", m.SubsTotal,
		"hours", round(totalHours, 2), "snr", round(m.SNR, 2), "sigma_now", m.NoiseNow, "b", m.NoiseB,
		"gain_per_hour_pct", round(m.GainPerHourPct, 2), "low_confidence", m.LowConfidence}
	if m.Depth != nil {
		args = append(args, "depth", round(*m.Depth, 2), "zero_point", round(*m.ZeroPoint, 3))
	}
	if m.LowReason != "" {
		args = append(args, "reason", m.LowReason)
	}
	args = append(args, "duration", time.Since(start).Round(time.Second))
	slog.Info("Goal measurement", args...)
	return nil
}

func finite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func maskRecord(stack app.Stack, res goals.Result, m app.GoalMeasurement) (*app.GoalMask, error) {
	bits := res.Masks.Bits()
	data, err := goals.CompressMask(bits)
	if err != nil {
		return nil, fmt.Errorf("compress goal mask: %w", err)
	}
	gm := &app.GoalMask{Object: stack.Object, Filter: stack.Filter, StackID: m.StackID, MasterRevision: m.MasterRevision,
		Width: res.BW, Height: res.BH, Bin: goals.NoiseBin,
		FrameWidth: stack.Width, FrameHeight: stack.Height, Source: goals.NoiseMaskFaint, NoiseMask: res.NoiseMask,
		Sky: res.Sky, BandLo: finite(res.BandLo), BandHi: finite(res.BandHi), Subs: m.Subs, Data: data, MeasuredAt: m.MeasuredAt}
	if m.RegionHash != "" {
		gm.Source = goals.NoiseMaskRegion
	}
	for _, v := range bits {
		if v&goals.MaskCovered != 0 {
			gm.Covered++
		}
		if v&goals.MaskBand != 0 {
			gm.Band++
		}
		if v&goals.MaskStar != 0 {
			gm.Stars++
		}
		if v&goals.MaskSky != 0 {
			gm.SkyPixels++
		}
	}
	return gm, nil
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

func (r *Runner) stream(ctx context.Context, stack app.Stack, rows []subRow, subs []goals.Sub, meas *goals.Measurer, skyRates []float64) error {
	g, gctx := errgroup.WithContext(ctx)
	ch := make(chan goals.Binned, 1)
	g.Go(func() error {
		defer close(ch)
		for i, row := range rows {
			if r.stopping(gctx) {
				return context.Canceled
			}
			if err := r.waitIdle(gctx); err != nil {
				return err
			}
			binned, err := r.load(gctx, stack, row.RegisteredKey, subs[i].Exposure)
			if err != nil {
				return err
			}
			skyRates[i] = binned.SkyRate
			select {
			case ch <- binned:
			case <-gctx.Done():
				return gctx.Err()
			}
		}
		return nil
	})
	g.Go(func() error {
		i := 0
		for b := range ch {
			if err := meas.Add(i, b); err != nil {
				return err
			}
			i++
		}
		if gctx.Err() == nil && i != len(rows) {
			return fmt.Errorf("added %d of %d subs", i, len(rows))
		}
		return nil
	})
	return g.Wait()
}

func (r *Runner) load(ctx context.Context, stack app.Stack, key string, exposure float64) (goals.Binned, error) {
	b, err := r.objects.Get(ctx, key)
	if err != nil {
		return goals.Binned{}, fmt.Errorf("fetch %s: %w", key, err)
	}
	im, err := imagedata.Decode(b)
	if err != nil {
		return goals.Binned{}, fmt.Errorf("decode %s: %w", key, err)
	}
	if im.W != stack.Width || im.H != stack.Height {
		return goals.Binned{}, fmt.Errorf("%s is %dx%d, master %dx%d", key, im.W, im.H, stack.Width, stack.Height)
	}
	binned, err := goals.Bin(im.Plane(0), im.W, im.H, exposure, r.opts.Saturation)
	if err != nil {
		return goals.Binned{}, fmt.Errorf("bin %s: %w", key, err)
	}
	return binned, nil
}

func (r *Runner) depth(ctx context.Context, stack app.Stack, res goals.Result, m *app.GoalMeasurement) {
	m.PixelScale = 0
	var tr app.TargetReference
	if err := r.db.WithContext(ctx).Where(columnObject+" = ?", stack.Object).First(&tr).Error; err != nil || tr.WCS == nil {
		return
	}
	var cards []frameheader.Card
	if err := json.Unmarshal([]byte(*tr.WCS), &cards); err != nil {
		return
	}
	kw := frameheader.Keywords{}
	for _, c := range cards {
		if _, dup := kw[c.Name]; !dup {
			kw[c.Name] = c.Value
		}
	}
	w, ok := goals.ParseWCS(kw)
	if !ok {
		return
	}
	m.PixelScale = w.PixelScaleArcsec()
	ra, dec, radius := w.Field(stack.Width, stack.Height)
	if line, ok := goals.NarrowbandLine(stack.Filter); ok {
		xp, err := xpStars(ctx, r.db, r.XP, stack.Object, ra, dec, radius)
		if err == nil && r.applyZeroPoint(res, stack, w, goals.LineStars(xp, line.Lambda), m) {
			m.DepthSystem, m.DepthBand, m.DepthApprox = goals.SystemXPAB, line.Label, false
			return
		}
		if err != nil {
			slog.Warn("No Gaia XP photometry for the narrowband zero point; using Gaia G", "object", stack.Object, columnFilter, stack.Filter, "error", err)
		}
	}
	stars, err := catalogStars(ctx, r.db, r.stars, stack.Object, ra, dec, radius)
	if err != nil {
		slog.Warn("No Gaia stars for the zero point", "object", stack.Object, "error", err)
		return
	}
	if r.applyZeroPoint(res, stack, w, stars, m) {
		m.DepthSystem, m.DepthBand, m.DepthApprox = goals.SystemGaiaG, goals.BandGaiaG, goals.IsNarrowband(stack.Filter)
	}
}

func (r *Runner) applyZeroPoint(res goals.Result, stack app.Stack, w goals.WCS, stars []goals.CatalogStar, m *app.GoalMeasurement) bool {
	zp, n, ok := goals.ZeroPoint(res, stack.Height, w, stars)
	m.ZeroPointStars = n
	if !ok {
		return false
	}
	d, ok := goals.Depth(zp, res.NoiseNow, m.PixelScale)
	if !ok {
		return false
	}
	m.ZeroPoint, m.Depth = &zp, &d
	return true
}

func skySamples(m app.GoalMeasurement, rows []subRow, skyRates []float64) []app.SkySample {
	if m.ZeroPoint == nil || m.DepthSystem != goals.SystemGaiaG || !skybright.Broadband(m.Filter) {
		return nil
	}
	var samples []app.SkySample
	for i, row := range rows {
		mag, ok := goals.SkyBrightness(*m.ZeroPoint, skyRates[i], m.PixelScale)
		if !ok || row.FrameID == 0 {
			continue
		}
		samples = append(samples, app.SkySample{FrameID: row.FrameID, Object: m.Object, Filter: m.Filter, Night: row.Night, DateObs: row.DateObs,
			SkyRate: skyRates[i], ZeroPoint: *m.ZeroPoint, PixelScale: m.PixelScale, SkyMag: mag, MeasuredAt: m.MeasuredAt})
	}
	return samples
}

func (r *Runner) refitStored(ctx context.Context) error {
	var ms []app.GoalMeasurement
	if err := r.db.WithContext(ctx).Where("levels < ? AND error IS NULL AND subs > 0", goals.MinFloorLevels).Order("id").Find(&ms).Error; err != nil {
		return fmt.Errorf("load goal measurements: %w", err)
	}
	n := 0
	for i := range ms {
		m := &ms[i]
		if !goals.RefitWithoutFloor(m) {
			continue
		}
		if err := r.db.WithContext(ctx).Model(m).
			Select("noise_a", "noise_b", "noise_now", "gain_per_hour_pct", "snr", "depth", "low_reason", "low_confidence").
			Updates(m).Error; err != nil {
			return fmt.Errorf("refit %s %s: %w", m.Object, m.Filter, err)
		}
		n++
	}
	if n > 0 {
		slog.Info("Refit stored goal measurements without a noise floor", "rows", n)
	}
	return nil
}

func (r *Runner) save(ctx context.Context, m app.GoalMeasurement, mask *app.GoalMask, samples []app.SkySample) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current app.Stack
		if tx.Name() == "sqlite" {
			// SQLite has no SELECT FOR UPDATE. Reserve the write lock
			// before reading the revision so it can't change before commit.
			if err := tx.Model(&app.Stack{}).Where("id = ?", m.StackID).UpdateColumn("subs", gorm.Expr("subs")).Error; err != nil {
				return err
			}
		}
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, m.StackID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errSuperseded
		}
		if err != nil {
			return err
		}
		if current.Object != m.Object || current.Filter != m.Filter || current.Subs == 0 || current.Subs != m.SubsTotal ||
			current.NeedsRebuild || current.GoalInputsDirty || m.MasterRevision == "" || m.MasterRevision != current.MasterRevision {
			return errSuperseded
		}
		m.WasMeasured = m.Error == nil
		if !m.WasMeasured {
			var previous app.GoalMeasurement
			err := tx.Select("error", "was_measured").Where("object = ? AND filter = ?", m.Object, m.Filter).Take(&previous).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			m.WasMeasured = err == nil && (previous.Error == nil || previous.WasMeasured)
		}
		upsert := clause.OnConflict{Columns: []clause.Column{{Name: columnObject}, {Name: columnFilter}}, UpdateAll: true}
		if err := tx.Clauses(upsert).Create(&m).Error; err != nil {
			return err
		}
		if mask == nil {
			return tx.Where(columnObject+" = ? AND "+columnFilter+" = ?", m.Object, m.Filter).Delete(&app.GoalMask{}).Error
		}
		if err := tx.Clauses(upsert).Create(mask).Error; err != nil {
			return err
		}
		if len(samples) > 0 {
			return tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "frame_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"object", "filter", "night", "date_obs", "sky_rate", "zero_point", "pixel_scale", "sky_mag", "measured_at"}),
			}).Create(&samples).Error
		}
		return nil
	})
}
