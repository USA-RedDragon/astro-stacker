package planning

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/frameheader"
	"github.com/USA-RedDragon/astro-stacker/internal/goals"
	"github.com/USA-RedDragon/astro-stacker/internal/mosaics"
	"github.com/USA-RedDragon/astro-stacker/internal/ruleweights"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/USA-RedDragon/astro-stacker/internal/store/tables"
	"github.com/USA-RedDragon/astro-stacker/internal/tslink"
	"github.com/USA-RedDragon/astro-stacker/internal/tsmigration"
	"gorm.io/gorm"
)

func Priorities() []string { return []string{"Low", "Normal", "High"} }

func States() []string { return []string{"Draft", "Active", "Inactive", "Closed"} }

type Rule struct {
	Name          string  `json:"name"`
	DefaultWeight float64 `json:"defaultWeight"`
	New           bool    `json:"new"`
	Description   string  `json:"description"`
}

func Rules() []Rule {
	return []Rule{
		{Name: "Project Priority", DefaultWeight: 50, Description: "High 1.0, Normal 0.5, Low 0."},
		{Name: "Setting Soonest", DefaultWeight: 50, Description: "Higher the sooner the target sets tonight."},
		{Name: "Percent Complete", DefaultWeight: 50, Description: "Scoring input only, not shown as progress: average completion of the target's enabled exposure plans: the goal where the stacker publishes one, otherwise accepted (or acquired) against desired."},
		{Name: "Target Switch Penalty", DefaultWeight: 67, Description: "1.0 for the target already running."},
		{Name: "Mosaic Completion", DefaultWeight: 0, Description: "Stock rule: favours a panel behind the mosaic's average."},
		{Name: "Panel Deficit", DefaultWeight: 0, Description: fmt.Sprintf("Steers time to the panel and filter furthest behind its goal. With Even Panels on, a mosaic with %d or more enabled panels instead steers time to the panel furthest below its fair share of this season's imaging hours.", mosaics.EvenPanelsMinPanels)},
		{Name: "Meridian Window Priority", DefaultWeight: 75, Description: "Favours targets inside their meridian window."},
		{Name: "Meridian Flip Penalty", DefaultWeight: 0, Description: "Avoids targets about to need a flip."},
		{Name: "Smart Exposure Order", DefaultWeight: 0, Description: "Favours filters that suit tonight's moon. Scores 0 unless the project has Smart Exposure Order turned on."},
		{Name: "Novelty", DefaultWeight: 10, New: true, Description: "Favours targets with little data over deepening ones that already have plenty. 1.0 with no data, falling to 0 as the least complete plan finishes, and 20% lower once it has an hour or more."},
		{Name: "Rarity", DefaultWeight: 20, New: true, Description: "Favours targets with a short or closing season. 1.0 with 10 or fewer usable nights left, 0 with 120 or more. Nights count only when the target clears the horizon, its maximum altitude, its meridian window and the moon avoidance of at least one filter."},
		{Name: RuleConditionMatch, DefaultWeight: 0, New: true, Description: "Favours targets that suit tonight: high in the sky against their own peak, a filter the moon allows (narrowband shrugs off a bright moon, broadband doesn't), and the sky quality the stacker measured on the last three hours of subs (poor skies favour narrowband)."},
		{Name: RuleSeasonalRunway, DefaultWeight: 0, New: true, Description: "Favours targets that will run out of season before they finish: the hours their goals still need against 30% of the usable hours left in their season (3 h a night when the season has no hour count). 1.0 when they won't make it."},
		{Name: RuleSeasonPriority, DefaultWeight: 0, New: true, Description: "Favours targets whose goals need much of the imaging time left in their season: hours still needed (the goal measurement, or the plan counts until measured) against the dark hours above the minimum altitude until the season ends, weighted by how often each month has been an imaging night. Score = needed / (needed + available): 0.5 when it needs all of it. Every active target, single or mosaic panel."},
	}
}

const (
	RuleConditionMatch   = "Condition Match"
	RuleSeasonalRunway   = "Seasonal Runway"
	RuleSeasonPriority   = "Season Priority"
	SwitchFilterSteering = "Filter Steering"
)

type RuleWeight struct {
	Name    string  `json:"name"`
	Weight  float64 `json:"weight"`
	Missing bool    `json:"missing"`
}

type Plan struct {
	ID             int     `json:"id"`
	GUID           string  `json:"guid"`
	TemplateID     int     `json:"templateId"`
	Template       string  `json:"template"`
	Filter         string  `json:"filter"`
	Exposure       float64 `json:"exposure"`
	ExposureRaw    float64 `json:"exposureRaw"`
	Desired        int     `json:"desired"`
	Acquired       int     `json:"acquired"`
	Accepted       int     `json:"accepted"`
	Enabled        bool    `json:"enabled"`
	Gain           *int    `json:"gain"`
	MoonSeparation float64 `json:"moonSeparation"`
	MoonWidth      int     `json:"moonWidth"`
	Percent        float64 `json:"percentComplete"`
	Basis          string  `json:"completionBasis"`
	GoalDriven     bool    `json:"goalDriven"`
	Complete       bool    `json:"complete"`
	CountPercent   float64 `json:"countPercent"`
	CountBasis     string  `json:"countBasis"`
}

type FilterGoal struct {
	Filter       string            `json:"filter"`
	StackKey     string            `json:"stackFilter"`
	Goal         *goals.Goal       `json:"goal"`
	GoalSet      bool              `json:"goalSet"`
	DefaultGoal  goals.Goal        `json:"defaultGoal"`
	Measured     bool              `json:"measured"`
	Status       string            `json:"status"`
	Measurement  *Measurement      `json:"measurement,omitempty"`
	Progress     *goals.Progress   `json:"progress,omitempty"`
	Readiness    *goals.Readiness  `json:"readiness,omitempty"`
	Error        string            `json:"error,omitempty"`
	Percent      float64           `json:"percentComplete"`
	Basis        string            `json:"completionBasis"`
	Accepted     int               `json:"accepted"`
	Desired      int               `json:"desired"`
	ExposureHr   float64           `json:"acceptedHours"`
	Enough       bool              `json:"enough"`
	GoalProgress *float64          `json:"goalProgress"`
	NotMeasured  string            `json:"notMeasured,omitempty"`
	PlateauAt    goals.Plateau     `json:"plateauAt"`
	Body         *goals.BodyStatus `json:"body,omitempty"`
}

type Season struct {
	NightsLeft  int    `json:"nightsLeft"`
	OutOfSeason bool   `json:"outOfSeason"`
	SeasonEnd   string `json:"seasonEnd,omitempty"`
	ComputedFor string `json:"computedFor,omitempty"`
}

type Target struct {
	ID       int                 `json:"id"`
	GUID     string              `json:"guid"`
	Name     string              `json:"name"`
	Active   bool                `json:"active"`
	RAHours  *float64            `json:"raHours"`
	Dec      *float64            `json:"dec"`
	Rotation *float64            `json:"rotation"`
	Panel    int                 `json:"panel,omitempty"`
	Plans    []Plan              `json:"plans"`
	Goals    []FilterGoal        `json:"goals"`
	Weakest  *FilterGoal         `json:"weakest,omitempty"`
	Least    Least               `json:"least"`
	Progress float64             `json:"progress"`
	Percent  float64             `json:"percentComplete"`
	EffHours float64             `json:"effectiveHours"`
	HoursSrc string              `json:"effectiveHoursBasis"`
	Driven   bool                `json:"goalDriven"`
	Season   *Season             `json:"season,omitempty"`
	Novelty  float64             `json:"novelty"`
	Rarity   float64             `json:"rarity"`
	LastSub  *time.Time          `json:"lastSub,omitempty"`
	SetName  string              `json:"exposureSet"`
	GoalMode goals.Kind          `json:"goalMode"`
	Links    []tslink.ObjectLink `json:"objectLinks"`
	BodyKind string              `json:"bodyKind,omitempty"`
}

type Project struct {
	ID              int          `json:"id"`
	GUID            string       `json:"guid"`
	Name            string       `json:"name"`
	Description     string       `json:"description"`
	State           string       `json:"state"`
	Priority        string       `json:"priority"`
	MinimumTime     int          `json:"minimumTime"`
	MinimumAltitude float64      `json:"minimumAltitude"`
	IsMosaic        bool         `json:"isMosaic"`
	Targets         []Target     `json:"targets"`
	SetName         string       `json:"exposureSet"`
	Progress        float64      `json:"progress"`
	WeakestTarget   string       `json:"weakestTarget,omitempty"`
	Weakest         *FilterGoal  `json:"weakest,omitempty"`
	Least           Least        `json:"least"`
	Season          *Season      `json:"season,omitempty"`
	Novelty         float64      `json:"novelty"`
	Rarity          float64      `json:"rarity"`
	LastSub         *time.Time   `json:"lastSub,omitempty"`
	RuleWeights     []RuleWeight `json:"ruleWeights"`
	FilterSteering  RuleWeight   `json:"filterSteering"`
	WeightDiffs     []WeightDiff `json:"weightDiffs"`
	GoalDriven      bool         `json:"goalDriven"`
	Grader          bool         `json:"grader"`
	Completion      Prefs        `json:"completion"`

	DitherEvery           *int     `json:"ditherEvery"`
	FilterSwitchFrequency *int     `json:"filterSwitchFrequency"`
	FlatsHandling         *int     `json:"flatsHandling"`
	SmartExposureOrder    *bool    `json:"smartExposureOrder"`
	MeridianWindow        *int     `json:"meridianWindow"`
	UseCustomHorizon      *bool    `json:"useCustomHorizon"`
	HorizonOffset         *float64 `json:"horizonOffset"`
	MaximumAltitude       *float64 `json:"maximumAltitude"`

	ProfileID       string `json:"-"`
	MinAltitudeNull bool   `json:"-"`
}

type Template struct {
	ID              int     `json:"id"`
	GUID            string  `json:"guid"`
	Name            string  `json:"name"`
	Filter          string  `json:"filter"`
	DefaultExposure float64 `json:"defaultExposure"`
	Gain            *int    `json:"gain"`
	Offset          *int    `json:"offset"`
	Bin             *int    `json:"bin"`
	TwilightLevel   *string `json:"twilight"`
	MoonEnabled     bool    `json:"moonEnabled"`
	MoonSeparation  float64 `json:"moonSeparation"`
	MoonWidth       int     `json:"moonWidth"`
	MoonDown        bool    `json:"moonDown"`
	MaximumHumidity float64 `json:"maximumHumidity"`
	UsedByPlans     int     `json:"usedByPlans"`
	UsedByTargets   int     `json:"usedByTargets"`
	Retired         bool    `json:"retired"`
	Managed         bool    `json:"-"`
}

type Inputs struct {
	Goals         map[goals.Key]goals.Goal
	GoalFilters   map[goals.Key]string
	ObjectsByGUID map[string][]string
	Links         map[string]tslink.ObjectLink
	Now           time.Time

	settings goals.Settings
}

func (in Inputs) linksFor(tr targetRow) []tslink.ObjectLink {
	guid := deref(tr.GUID)
	objs := in.objectsFor(tr)
	out := make([]tslink.ObjectLink, 0, len(objs))
	for _, obj := range objs {
		if l, ok := in.Links[obj]; ok && l.TargetGUID == guid {
			out = append(out, l)
			continue
		}
		out = append(out, tslink.NameLink(obj, guid))
	}
	return out
}

func (in Inputs) objectsFor(t targetRow) []string {
	if g := deref(t.GUID); g != "" {
		if objs := in.ObjectsByGUID[g]; len(objs) > 0 {
			if !slices.Contains(objs, t.Name) {
				return append([]string{t.Name}, objs...)
			}
			return objs
		}
	}
	return []string{t.Name}
}

type Snapshot struct {
	Backfill  *goals.Backfill `json:"goalBackfill,omitempty"`
	Frame     Frame           `json:"frame"`
	Projects  []Project       `json:"projects"`
	Templates []Template      `json:"templates"`
	Filters   []Filter        `json:"filters"`
	Sets      []ExposureSet   `json:"sets"`
	Rules     []Rule          `json:"rules"`
	Defaults  Defaults        `json:"defaults"`

	GlobalWeights GlobalWeights `json:"globalWeights"`

	projectRows      []projectRow
	all              []Template
	templateProfiles map[int]string
	weightsBy        map[int]map[string]float64
	goalSettings     goals.Settings
}

func twilightName(v *int) *string {
	if v == nil {
		return nil
	}
	name := fmt.Sprintf("Unknown level %d", *v)
	switch *v {
	case 0:
		name = "Nighttime"
	case 1:
		name = "Astronomical"
	case 2:
		name = "Nautical"
	case 3:
		name = "Civil"
	}
	return &name
}

func label(list []string, i int) string {
	if i >= 0 && i < len(list) {
		return list[i]
	}
	return "Unknown"
}

func deref[T any](p *T) T {
	var z T
	if p == nil {
		return z
	}
	return *p
}

func Rarity(s *Season) float64 {
	if s == nil || s.OutOfSeason {
		return 0
	}
	return math.Max(0, math.Min(1, float64(120-s.NightsLeft)/110))
}

type rows struct {
	projects  []projectRow
	targets   []targetRow
	plans     []planRow
	templates []templateRow
	roles     map[int]string
	oldExp    map[int]float64
	weights   []ruleWeightRow
	saved     ruleweights.Saved
	seasons   map[string]Season
	lastBy    map[int]time.Time
	meas      map[goals.Key]app.GoalMeasurement
	prior     map[goals.Key]bool
	stacks    map[goals.Key]bool
	subs      map[goals.Key]int
	prefs     map[string]Prefs
	bodies    goals.BodyInputs
}

func loadRows(ctx context.Context, sched, appDB *gorm.DB, now time.Time) (*rows, error) {
	db := sched.WithContext(ctx)
	r := &rows{seasons: map[string]Season{}, lastBy: map[int]time.Time{}, meas: map[goals.Key]app.GoalMeasurement{}, stacks: map[goals.Key]bool{}}
	for _, q := range []any{&r.projects, &r.targets, &r.plans, &r.templates} {
		if err := db.Order(`"Id"`).Find(q).Error; err != nil {
			return nil, err
		}
	}
	if err := db.Find(&r.weights).Error; err != nil {
		return nil, err
	}
	roles, err := loadRoles(ctx, db)
	if err != nil {
		return nil, err
	}
	r.roles = roles
	if r.oldExp, err = tsmigration.OldDefaults(ctx, db); err != nil {
		return nil, err
	}
	hasSeasons, err := tables.Has(ctx, db, "ts_target_season")
	if err != nil {
		return nil, err
	}
	if hasSeasons {
		var rs []seasonRow
		if err := db.Find(&rs).Error; err != nil {
			return nil, err
		}
		for _, x := range rs {
			r.seasons[x.TargetGUID] = Season{NightsLeft: x.NightsLeft, OutOfSeason: x.OutOfSeason != 0, SeasonEnd: deref(x.SeasonEnd), ComputedFor: deref(x.ComputedFor)}
		}
	}
	type lastRow struct {
		TargetID int   `gorm:"column:target_id"`
		Last     int64 `gorm:"column:last"`
	}
	var lasts []lastRow
	hasAcquired, err := tables.Has(ctx, db, "acquiredimage")
	if err != nil {
		return nil, err
	}
	if hasAcquired {
		if err := db.Raw(`SELECT "targetId" AS target_id, max(acquireddate) AS last FROM acquiredimage GROUP BY "targetId"`).Scan(&lasts).Error; err != nil {
			return nil, err
		}
	}
	for _, l := range lasts {
		if l.Last > 0 {
			r.lastBy[l.TargetID] = fromTicks(l.Last)
		}
	}
	if appDB != nil {
		hasStacks, err := tables.Has(ctx, appDB, "stacks")
		if err != nil {
			return nil, err
		}
		if hasStacks {
			if err := r.loadMasterProgress(ctx, appDB); err != nil {
				return nil, err
			}
		}
	}
	if r.bodies, err = goals.LoadBodyInputs(ctx, appDB, sched, now, nil); err != nil {
		slog.Warn("Could not load the moving-body targets for planning", "error", err)
	}
	if r.prefs, err = loadPrefs(ctx, db); err != nil {
		return nil, err
	}
	if r.saved, err = ruleweights.Load(ctx, appDB); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *rows) loadMasterProgress(ctx context.Context, appDB *gorm.DB) error {
	var ms []app.GoalMeasurement
	if err := goals.CurrentMeasurements(appDB.WithContext(ctx)).Find(&ms).Error; err != nil {
		return err
	}
	for _, m := range ms {
		r.meas[goals.Key{Object: m.Object, Filter: m.Filter}] = m
	}
	var prior []goals.Key
	if err := appDB.WithContext(ctx).Model(&app.GoalMeasurement{}).Select("object", "filter").Where("error IS NULL OR was_measured = ?", true).Find(&prior).Error; err != nil {
		return err
	}
	r.prior = make(map[goals.Key]bool, len(prior))
	for _, k := range prior {
		r.prior[k] = true
	}
	var stacks []app.Stack
	if err := appDB.WithContext(ctx).Select("object", "filter", "subs").Where("subs > 0").Find(&stacks).Error; err != nil {
		return err
	}
	r.subs = make(map[goals.Key]int, len(stacks))
	for _, s := range stacks {
		k := goals.Key{Object: s.Object, Filter: s.Filter}
		r.stacks[k], r.subs[k] = true, s.Subs
	}
	return nil
}

type index struct {
	tmplBy      map[int]templateRow
	plansBy     map[int][]planRow
	usedPlans   map[int]int
	usedTargets map[int]map[int]bool
	targetsBy   map[int][]targetRow
	weightsBy   map[int]map[string]float64
}

func (r *rows) index() index {
	x := index{tmplBy: map[int]templateRow{}, plansBy: map[int][]planRow{}, usedPlans: map[int]int{},
		usedTargets: map[int]map[int]bool{}, targetsBy: map[int][]targetRow{}, weightsBy: map[int]map[string]float64{}}
	for _, t := range r.templates {
		x.tmplBy[t.ID] = t
	}
	for _, p := range r.plans {
		if p.TargetID == nil {
			continue
		}
		x.plansBy[*p.TargetID] = append(x.plansBy[*p.TargetID], p)
		if p.TemplateID != nil {
			x.usedPlans[*p.TemplateID]++
			if x.usedTargets[*p.TemplateID] == nil {
				x.usedTargets[*p.TemplateID] = map[int]bool{}
			}
			x.usedTargets[*p.TemplateID][*p.TargetID] = true
		}
	}
	for _, t := range r.targets {
		if t.ProjectID != nil {
			x.targetsBy[*t.ProjectID] = append(x.targetsBy[*t.ProjectID], t)
		}
	}
	for _, w := range r.weights {
		if w.ProjectID == nil {
			continue
		}
		if x.weightsBy[*w.ProjectID] == nil {
			x.weightsBy[*w.ProjectID] = map[string]float64{}
		}
		x.weightsBy[*w.ProjectID][w.Name] = w.Weight
	}
	return x
}

func Load(ctx context.Context, sched, appDB *gorm.DB, in Inputs) (*Snapshot, error) {
	if sched == nil {
		return nil, errors.New("no scheduler database")
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	r, err := loadRows(ctx, sched, appDB, now)
	if err != nil {
		return nil, err
	}
	settings, err := goals.LoadSettings(ctx, sched)
	if err != nil {
		return nil, err
	}
	x := r.index()
	out := &Snapshot{Rules: Rules(), projectRows: r.projects, templateProfiles: map[int]string{}, goalSettings: settings}
	in.settings = settings
	out.weightsBy = x.weightsBy
	for _, pr := range r.projects {
		out.Projects = append(out.Projects, buildProject(pr, r, x, in))
	}
	out.GlobalWeights = buildGlobalWeights(r.saved, r.projects, x.weightsBy)
	out.GlobalWeights.compare(out.Projects, x.weightsBy)
	for i := range out.Projects {
		out.Projects[i].WeightDiffs = ProjectDiffs(out.GlobalWeights.Weights, x.weightsBy[out.Projects[i].ID], out.Projects[i].IsMosaic)
	}
	out.all = []Template{}
	for _, t := range r.templates {
		out.templateProfiles[t.ID] = t.ProfileID
		tm := Template{
			ID: t.ID, GUID: deref(t.GUID), Name: t.Name, Filter: t.FilterName, DefaultExposure: t.DefaultExposure,
			Gain: t.Gain, Offset: t.Offset, Bin: t.Bin, TwilightLevel: twilightName(t.TwilightLevel),
			MoonEnabled: deref(t.MoonEnabled) != 0, MoonSeparation: t.MoonSeparation, MoonWidth: deref(t.MoonWidth),
			MoonDown: deref(t.MoonDownEnabled) != 0, MaximumHumidity: t.MaximumHumidity,
			UsedByPlans: x.usedPlans[t.ID], UsedByTargets: len(x.usedTargets[t.ID]),
			Managed: r.roles[t.ID] == RoleManaged, Retired: r.roles[t.ID] == RoleRetired,
		}
		out.all = append(out.all, tm)
		if !tm.Managed {
			out.Templates = append(out.Templates, tm)
		}
	}
	out.Sets, out.Defaults = DeriveSets(out.Projects), defaultsFor(out.all)
	out.Defaults.PanelDeficitWeight = out.GlobalWeights.Weights[ruleweights.PanelDeficit]
	out.Defaults.ProjectSettings = out.ProjectSettingsFor(defaultProfile(r.projects))
	out.Filters = out.buildFilters(out.FilterProfile())
	return out, nil
}

func buildProject(pr projectRow, r *rows, x index, in Inputs) Project {
	p := Project{
		ID: pr.ID, GUID: deref(pr.GUID), Name: pr.Name, Description: deref(pr.Description),
		State: label(States(), pr.State), Priority: label(Priorities(), pr.Priority),
		MinimumTime: pr.MinimumTime, MinimumAltitude: deref(pr.MinimumAltitude), MinAltitudeNull: pr.MinimumAltitude == nil, IsMosaic: pr.IsMosaic != 0,
		ProfileID: pr.ProfileID,
		Progress:  1, Grader: pr.EnableGrader != 0, Completion: prefsFor(r.prefs, pr.ProfileID),
	}
	p.DitherEvery, p.FilterSwitchFrequency, p.FlatsHandling = pr.DitherEvery, pr.FilterSwitchFrequency, pr.FlatsHandling
	p.SmartExposureOrder, p.MeridianWindow, p.UseCustomHorizon = intFlag(pr.SmartExposureOrder), pr.MeridianWindow, intFlag(pr.UseCustomHorizon)
	p.HorizonOffset, p.MaximumAltitude = pr.HorizonOffset, pr.MaximumAltitude
	env := targetEnv{oldExp: r.oldExp, meas: r.meas, prior: r.prior, stacks: r.stacks, subs: r.subs, grader: p.Grader, prefs: p.Completion, bodies: r.bodies}
	for _, rule := range Rules() {
		w, ok := x.weightsBy[pr.ID][rule.Name]
		p.RuleWeights = append(p.RuleWeights, RuleWeight{Name: rule.Name, Weight: w, Missing: !ok})
	}
	sw, ok := x.weightsBy[pr.ID][SwitchFilterSteering]
	p.FilterSteering = RuleWeight{Name: SwitchFilterSteering, Weight: sw, Missing: !ok}
	projSets := make([]string, 0, len(x.targetsBy[pr.ID]))
	var bestSeason *Season
	anySeason := false
	for _, tr := range x.targetsBy[pr.ID] {
		t := buildTarget(tr, x.plansBy[tr.ID], x.tmplBy, env, in)
		if s, ok := r.seasons[t.GUID]; ok && t.GUID != "" {
			t.Season = &s
			anySeason = true
			if !s.OutOfSeason && (bestSeason == nil || s.NightsLeft < bestSeason.NightsLeft) {
				bestSeason = &s
			}
		}
		t.Rarity = Rarity(t.Season)
		if l, ok := r.lastBy[tr.ID]; ok {
			t.LastSub = &l
			if p.LastSub == nil || l.After(*p.LastSub) {
				p.LastSub = &l
			}
		}
		if t.Active && t.Progress < p.Progress {
			p.Progress, p.WeakestTarget, p.Weakest, p.Novelty = t.Progress, t.Name, t.Weakest, t.Novelty
		}
		for _, g := range t.Goals {
			p.GoalDriven = p.GoalDriven || g.GoalSet
		}
		projSets = append(projSets, t.SetName)
		p.Targets = append(p.Targets, t)
	}
	finishProject(&p, bestSeason, anySeason, projSets)
	return p
}

func finishProject(p *Project, bestSeason *Season, anySeason bool, projSets []string) {
	if p.Progress == 1 && p.Weakest == nil && len(p.Targets) > 0 {
		p.Novelty = p.Targets[0].Novelty
	}
	if len(p.Targets) == 0 {
		p.Progress = 0
		p.Novelty = 1
	}
	if bestSeason != nil {
		p.Season = bestSeason
	} else if anySeason {
		p.Season = &Season{OutOfSeason: true}
	}
	p.Rarity = Rarity(p.Season)
	p.SetName = commonSet(projSets)
	p.Least = leastOfTargets(p.Targets)
}

func commonSet(names []string) string {
	if len(names) == 0 {
		return "No targets"
	}
	first := names[0]
	for _, n := range names[1:] {
		if n != first {
			return "Mixed"
		}
	}
	return first
}

func panelNumber(name string) int {
	lower := strings.ToLower(name)
	i := strings.LastIndex(lower, "panel")
	if i < 0 {
		return 0
	}
	n := 0
	for _, c := range strings.TrimSpace(lower[i+5:]) {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

type targetEnv struct {
	oldExp map[int]float64
	meas   map[goals.Key]app.GoalMeasurement
	prior  map[goals.Key]bool
	stacks map[goals.Key]bool
	subs   map[goals.Key]int
	grader bool
	prefs  Prefs
	bodies goals.BodyInputs
}

func (in Inputs) targetGoalDriven(tr targetRow) bool {
	for k := range in.Goals {
		if k.Object == tr.Name || slices.Contains(in.objectsFor(tr), k.Object) {
			return true
		}
	}
	return false
}

func betterMeasurement(cand, cur app.GoalMeasurement) bool {
	if (cand.Error == nil) != (cur.Error == nil) {
		return cand.Error == nil
	}
	return cand.EffectiveHours > cur.EffectiveHours
}

func (in Inputs) measurementFor(tr targetRow, filter string, env targetEnv) (app.GoalMeasurement, goals.Key, bool, bool, int) {
	key := goals.Key{Object: tr.Name, Filter: filter}
	var m app.GoalMeasurement
	found, stacked, subs := false, false, 0
	for _, obj := range in.objectsFor(tr) {
		k := goals.Key{Object: obj, Filter: filter}
		stacked = stacked || env.stacks[k]
		subs = max(subs, env.subs[k])
		if cand, ok := env.meas[k]; ok && (!found || betterMeasurement(cand, m)) {
			m, found, key = cand, true, k
		}
	}
	if found {
		// Never pair a measured snapshot with a newer count or an alias's count.
		subs = m.SubsTotal
	}
	return m, key, found, stacked, subs
}

func (in Inputs) resolveBodyGoal(tr targetRow, g *FilterGoal, env targetEnv, guid, kind string) goals.Kind {
	objs := in.objectsFor(tr)
	g.DefaultGoal = goals.DefaultBodyGoal(kind, g.StackKey)
	g.DefaultGoal.TargetGUID, g.DefaultGoal.Filter = guid, g.Filter
	goal, set := goals.Goal{}, false
	for _, o := range objs {
		if goal, set = in.Goals[goals.Key{Object: o, Filter: g.StackKey}]; set {
			break
		}
	}
	if !set {
		goal = g.DefaultGoal
	}
	goal.Kind = goals.KindSNR
	if goal.SNR <= 0 {
		goal.SNR = g.DefaultGoal.SNR
	}
	goal.TargetGUID, goal.Filter = guid, g.Filter
	g.GoalSet = set
	g.Goal = &goal
	nights, subs := env.bodies.For(objs, g.StackKey)
	prog, rd, st := goals.EvaluateBodyTaken(kind, nights, goal, env.bodies.Tonight, subs, env.bodies.Taken(objs, g.StackKey))
	g.Body = &st
	g.Progress = prog
	switch {
	case prog != nil:
		g.Status, g.Measured = StatusMeasured, true
	case len(nights) > 0 || subs > 0:
		g.Status = StatusNotMeasured
	default:
		g.Status = StatusNoMaster
	}
	if set {
		g.Readiness = &rd
		return goals.KindSNR
	}
	return ""
}

func (in Inputs) resolveGoal(tr targetRow, g *FilterGoal, env targetEnv, guid string, driven bool) goals.Kind {
	if kind, ok := env.bodies.KindOf(in.objectsFor(tr)...); ok {
		return in.resolveBodyGoal(tr, g, env, guid, kind)
	}
	f := g.Filter
	m, key, found, stacked, subs := in.measurementFor(tr, g.StackKey, env)
	g.DefaultGoal = goals.DefaultGoal(g.StackKey)
	g.DefaultGoal.TargetGUID, g.DefaultGoal.Filter = guid, f
	goal, set := in.Goals[key]
	if !set {
		goal, set = in.Goals[goals.Key{Object: tr.Name, Filter: g.StackKey}]
	}
	g.GoalSet = set
	switch {
	case found && m.Error != nil:
		g.Status, g.Error = StatusFailed, *m.Error
	case found:
		g.Status, g.Measured = StatusMeasured, true
		g.Measurement = measurementOf(m)
	case stacked:
		g.Status = StatusNotMeasured
	default:
		g.Status = StatusNoMaster
	}
	if set || (driven && g.Measured) {
		if !set {
			goal = g.DefaultGoal
		}
		goal.TargetGUID, goal.Filter = guid, f
		g.Goal = &goal
	}
	if g.Goal != nil && g.Measured {
		ev := goals.Evaluate(m, *g.Goal)
		g.Progress = &ev
	}
	if set {
		var mp *app.GoalMeasurement
		if found {
			mp = &m
		}
		rd := goals.Ready(mp, g.Progress, subs)
		if !found && subs >= goals.MinSubs && slices.ContainsFunc(in.objectsFor(tr), func(o string) bool {
			return env.prior[goals.Key{Object: o, Filter: g.StackKey}]
		}) {
			rd.Open, rd.Reason = true, goals.ReasonMeasurementPending
		}
		g.Readiness = &rd
		return goal.Kind
	}
	return ""
}

// planExposure is the length a plan images at: its own, else the template
// it had before an open migration, else its template's default.
func planExposure(p planRow, tm templateRow, oldExp map[int]float64) float64 {
	if p.Exposure > 0 {
		return p.Exposure
	}
	if old, ok := oldExp[p.ID]; ok {
		return old
	}
	return tm.DefaultExposure
}

func buildTarget(tr targetRow, plans []planRow, tmplBy map[int]templateRow, env targetEnv, in Inputs) Target {
	t := Target{ID: tr.ID, GUID: deref(tr.GUID), Name: tr.Name, Active: tr.Active != 0, RAHours: tr.RA, Dec: tr.Dec, Rotation: tr.Rotation, Panel: panelNumber(tr.Name), GoalMode: goals.KindSNR, Links: in.linksFor(tr)}
	t.Driven = in.targetGoalDriven(tr)
	if kind, ok := env.bodies.KindOf(in.objectsFor(tr)...); ok {
		t.BodyKind = kind
	}
	byFilter := map[string]*FilterGoal{}
	var order []string
	var setNames []string
	var enabledPlans []int
	for _, p := range plans {
		tm := tmplBy[deref(p.TemplateID)]
		exp := planExposure(p, tm, env.oldExp)
		enabled := p.Enabled == nil || *p.Enabled != 0
		t.Plans = append(t.Plans, Plan{
			ID: p.ID, GUID: deref(p.GUID), TemplateID: deref(p.TemplateID), Template: tm.Name, Filter: tm.FilterName,
			Exposure: exp, ExposureRaw: p.Exposure, Desired: p.Desired, Acquired: p.Acquired, Accepted: p.Accepted,
			Enabled: enabled, Gain: tm.Gain, MoonSeparation: tm.MoonSeparation, MoonWidth: deref(tm.MoonWidth),
		})
		if !enabled {
			continue
		}
		enabledPlans = append(enabledPlans, len(t.Plans)-1)
		setNames = append(setNames, tm.Name)
		f := tm.FilterName
		g, ok := byFilter[f]
		if !ok {
			g = &FilterGoal{Filter: f, StackKey: frameheader.NormalizeFilter(f), Percent: math.Inf(1), Enough: true}
			byFilter[f] = g
			order = append(order, f)
		}
		g.Accepted += p.Accepted
		g.Desired += p.Desired
		g.ExposureHr += float64(p.Accepted) * exp / 3600
	}
	t.SetName = SetName(setNames)
	for _, f := range order {
		if k := in.resolveGoal(tr, byFilter[f], env, t.GUID, t.Driven); k != "" {
			t.GoalMode = k
		}
	}
	sum, minPct, novProg := 0.0, math.Inf(1), math.Inf(1)
	goalHours, countHours, anyGoal := math.Inf(1), 0.0, false
	for _, i := range enabledPlans {
		pl := &t.Plans[i]
		g := byFilter[pl.Filter]
		pl.GoalDriven = g.GoalSet
		pl.CountPercent, pl.CountBasis = planPercent(*pl, nil, env.grader, env.prefs)
		switch {
		case g.GoalSet && g.Progress == nil:
			pl.Percent, pl.Basis = 0, BasisCollecting
		case g.GoalSet:
			pl.Percent, pl.Basis = planPercent(*pl, g.Progress, env.grader, env.prefs)
		default:
			pl.Percent, pl.Basis = pl.CountPercent, pl.CountBasis
		}
		pl.Complete = pl.Percent >= 100
		if g.Readiness != nil {
			pl.Complete = !g.Readiness.Open
		}
		g.Enough = g.Enough && pl.Complete
		sum += pl.Percent
		minPct = math.Min(minPct, pl.Percent)
		if pl.Percent < g.Percent {
			g.Percent, g.Basis = pl.Percent, pl.Basis
		}
		goalProg, goalHrs := 0.0, 0.0
		if g.Progress != nil {
			goalProg, goalHrs = g.Progress.Progress, g.Progress.EffectiveHours
		}
		if g.GoalSet {
			novProg = math.Min(novProg, clamp01(goalProg))
		} else {
			novProg = math.Min(novProg, clamp01(pl.Percent/100))
		}
		if g.GoalSet {
			anyGoal = true
			goalHours = math.Min(goalHours, math.Max(0, goalHrs))
		} else {
			countHours += float64(max(0, pl.Accepted)) * math.Max(0, pl.Exposure) / 3600
		}
	}
	for _, f := range order {
		g := byFilter[f]
		if math.IsInf(g.Percent, 1) {
			g.Percent = 0
		}
		finishFilter(g)
		if t.Weakest == nil || g.Percent < t.Weakest.Percent {
			t.Weakest = g
		}
		t.Goals = append(t.Goals, *g)
	}
	t.Least = leastOfGoals(t.Name, t.Goals)
	if in.settings != nil {
		t.Least.CountBased = []string{}
		for _, g := range t.Goals {
			if _, ok := in.settings.For(t.GUID, g.Filter); !ok {
				t.Least.CountBased = append(t.Least.CountBased, g.Filter)
			}
		}
	}
	if len(enabledPlans) > 0 {
		t.Percent = sum / float64(len(enabledPlans)) / 100
		t.Progress = minPct / 100
	}
	if anyGoal {
		t.EffHours, t.HoursSrc = goalHours, "measured effective hours of the filters with a goal"
	} else {
		t.EffHours, t.HoursSrc = countHours, "accepted subs × exposure"
	}
	if math.IsInf(novProg, 1) {
		novProg = 0
	}
	t.Novelty = noveltyScore(novProg, t.EffHours)
	if t.Weakest != nil {
		w := *t.Weakest
		t.Weakest = &w
	}
	sort.SliceStable(t.Plans, func(i, j int) bool { return t.Plans[i].ID < t.Plans[j].ID })
	return t
}

func fromTicks(v int64) time.Time {
	if v > 600000000000000000 {
		return time.Unix((v-621355968000000000)/10000000, 0).UTC()
	}
	return time.Unix(v, 0).UTC()
}

func (s *Snapshot) Project(id int) (Project, bool) {
	i := slices.IndexFunc(s.Projects, func(p Project) bool { return p.ID == id })
	if i < 0 {
		return Project{}, false
	}
	return s.Projects[i], true
}

func (s *Snapshot) GoalSettings() goals.Settings { return s.goalSettings }
