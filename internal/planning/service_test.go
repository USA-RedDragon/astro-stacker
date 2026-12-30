package planning

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/goals"
	"github.com/USA-RedDragon/astro-stacker/internal/goals/goalstest"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/USA-RedDragon/astro-stacker/internal/tslink"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const (
	filterHa     = "H-a"
	filterO3     = "O-III"
	garlicNebula = "Garlic Nebula"
	setHOO       = "H-a, O-III"
	cygPanel1    = "Cygnis Loop Panel 1"
)

func testDBs(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	sched, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`create table project ("Id" integer primary key, "profileId" text, name text, description text, state integer, priority integer, minimumtime integer, minimumaltitude real, "maximumAltitude" real, "isMosaic" integer, enablegrader integer, guid text)`,
		`create table target ("Id" integer primary key, name text, active integer, ra real, "dec" real, rotation real, projectid integer, guid text)`,
		`create table exposuretemplate ("Id" integer primary key, "profileId" text, name text, filtername text, gain integer, "offset" integer, bin integer, twilightlevel integer, moonavoidanceenabled integer, moonavoidanceseparation real, moonavoidancewidth integer, maximumhumidity real, defaultexposure real, moonrelaxscale real, moondownenabled integer, ditherevery integer, guid text)`,
		`create table exposureplan ("Id" integer primary key, "profileId" text, exposure real, desired integer, acquired integer, accepted integer, targetid integer, "exposureTemplateId" integer, enabled integer, guid text)`,
		`create table ruleweight ("Id" integer primary key, name text, weight real, projectid integer)`,
		`create table acquiredimage ("Id" integer primary key, "projectId" integer, "targetId" integer, acquireddate integer, filtername text, "gradingStatus" integer, metadata text)`,
		`create table ts_target_season (target_guid text primary key, nights_left integer, out_of_season integer, season_end text, computed_for text, computed_at text)`,
		`insert into project values (5,'p','Cygnis Loop',null,1,0,90,15,0,1,1,'pg5'),(7,'p','Garlic Nebula',null,1,1,60,20,0,0,1,'pg7')`,
		`insert into target values (12,'Cygnis Loop Panel 1',1,20.8,30.7,0,5,'g12'),(13,'Cygnis Loop Panel 2',1,20.9,31.2,0,5,'g13'),(20,'Garlic Nebula',1,23.98,62.44,null,7,'g20')`,
		`insert into exposuretemplate values (1,'p','H-a','H-a',100,10,1,2,1,45,7,85,600,0,0,1,'t1'),(2,'p','O-III','O-III',100,10,1,2,1,45,7,85,600,0,0,1,'t2'),(3,'p','Luminance','Luminance',0,50,1,0,1,30,7,85,300,0,0,1,'t3')`,
		`insert into exposureplan values (40,'p',-1,300,350,180,12,1,1,'e40'),(41,'p',-1,300,300,200,12,2,1,'e41'),(42,'p',-1,300,10,10,13,1,1,'e42'),(43,'p',-1,300,10,10,13,2,1,'e43'),(50,'p',-1,100,64,64,20,1,1,'e50'),(51,'p',-1,100,47,47,20,2,1,'e51'),(52,'p',300,1,1,1,20,3,0,'e52')`,
		`insert into ruleweight values (1,'Project Priority',100,5),(2,'Target Switch Penalty',67,5),(3,'Filter Steering',100,5)`,
		`insert into acquiredimage values (1,5,13,638950000000000000,'H-a',1,'{}')`,
		`insert into ts_target_season values ('g12',40,0,null,'2026-10-09',null),('g13',35,0,null,'2026-10-09',null),('g20',0,1,null,'2026-10-09',null)`,
	}
	for _, s := range stmts {
		if err := sched.Exec(s).Error; err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	appDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := appDB.AutoMigrate(&app.Stack{}, &app.GoalMeasurement{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ms := []app.GoalMeasurement{
		{Object: cygPanel1, Filter: filterHa, Subs: 200, SNR: 8.4, EffectiveHours: 33.7, GainPerHourPct: 1.4, MeasuredAt: now},
		{Object: cygPanel1, Filter: filterO3, Subs: 200, SNR: 5.3, EffectiveHours: 35.2, GainPerHourPct: 1.3, MeasuredAt: now},
		{Object: garlicNebula, Filter: filterHa, Subs: 64, SNR: 11, EffectiveHours: 10.7, GainPerHourPct: 4, MeasuredAt: now},
		{Object: garlicNebula, Filter: filterO3, Subs: 47, SNR: 4.4, EffectiveHours: 7.8, GainPerHourPct: 5.8, MeasuredAt: now},
	}
	goalstest.Measurements(t, appDB, ms...)
	return sched, appDB
}

func TestFilterSteeringIsAProjectSwitchNotARule(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	s, err := Load(context.Background(), sched, appDB, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	cyg, _ := s.Project(5)
	if cyg.FilterSteering.Missing || cyg.FilterSteering.Weight != 100 || slices.ContainsFunc(cyg.RuleWeights, func(w RuleWeight) bool { return w.Name == SwitchFilterSteering }) {
		t.Fatalf("filter steering %+v in %+v", cyg.FilterSteering, cyg.RuleWeights)
	}
	garlic, _ := s.Project(7)
	if !garlic.FilterSteering.Missing || garlic.FilterSteering.Weight != 0 {
		t.Fatalf("garlic filter steering %+v", garlic.FilterSteering)
	}
	for _, r := range s.Rules {
		if (r.Name == RuleConditionMatch || r.Name == RuleSeasonalRunway || r.Name == RuleSeasonPriority) && (r.DefaultWeight != 0 || !r.New) {
			t.Errorf("rule %+v", r)
		}
	}
}

func checkCountDriven(t *testing.T, p1 Target) {
	t.Helper()
	if p1.Driven || p1.Goals[0].Goal != nil || p1.Goals[0].Progress != nil || p1.Goals[0].Measurement == nil || p1.Goals[0].Measurement.SNR != 8.4 {
		t.Fatalf("a target without goals must not be judged against the default goal: %+v", p1.Goals[0])
	}
	if math.Abs(p1.Percent-(60+200.0/3)/2/100) > 1e-9 || p1.HoursSrc != "accepted subs × exposure" || math.Abs(p1.EffHours-380*600.0/3600) > 1e-9 {
		t.Fatalf("panel 1 percent %v hours %v %q", p1.Percent, p1.EffHours, p1.HoursSrc)
	}
}

func TestLoadBuildsProjects(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	g := map[goals.Key]goals.Goal{{Object: garlicNebula, Filter: filterO3}: {Kind: goals.KindSNR, SNR: 5, PlateauStop: false}}
	s, err := Load(context.Background(), sched, appDB, Inputs{Goals: g})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Projects) != 2 || len(s.Templates) != 3 {
		t.Fatalf("%d projects %d templates", len(s.Projects), len(s.Templates))
	}
	cyg, _ := s.Project(5)
	if !cyg.IsMosaic || cyg.Priority != "Low" || len(cyg.Targets) != 2 {
		t.Fatalf("%+v", cyg)
	}
	if cyg.WeakestTarget != "Cygnis Loop Panel 2" || math.Abs(cyg.Progress-10.0/300) > 1e-9 || cyg.Weakest.Basis != BasisProvisional {
		t.Fatalf("weakest %q %v %+v", cyg.WeakestTarget, cyg.Progress, cyg.Weakest)
	}
	checkCountDriven(t, cyg.Targets[0])
	if cyg.Season == nil || cyg.Season.NightsLeft != 35 || math.Abs(cyg.Rarity-85.0/110) > 1e-9 {
		t.Fatalf("season %+v rarity %v", cyg.Season, cyg.Rarity)
	}
	if cyg.SetName != setHOO || cyg.LastSub == nil {
		t.Fatalf("set %q last %v", cyg.SetName, cyg.LastSub)
	}
	if cyg.RuleWeights[0].Weight != 100 || !cyg.RuleWeights[len(cyg.RuleWeights)-1].Missing {
		t.Fatalf("%+v", cyg.RuleWeights)
	}
	garlic, _ := s.Project(7)
	if garlic.Rarity != 0 || !garlic.Season.OutOfSeason {
		t.Fatalf("%+v", garlic.Season)
	}
	tg := garlic.Targets[0]
	if len(tg.Goals) != 2 || tg.SetName != setHOO || len(tg.Plans) != 3 {
		t.Fatalf("%+v", tg)
	}
	o3 := tg.Goals[1]
	if !o3.GoalSet || o3.Progress == nil || math.Abs(o3.Progress.Progress-(4.4/5)*(4.4/5)) > 1e-9 {
		t.Fatalf("%+v", o3)
	}
	if !garlic.GoalDriven {
		t.Fatalf("%+v", garlic)
	}
	checkGarlicPlans(t, tg)
	checkLeast(t, cyg, tg)
	if tg.Plans[2].Exposure != 300 || tg.Plans[0].Exposure != 600 {
		t.Fatalf("%+v", tg.Plans)
	}
}

func checkLeast(t *testing.T, cyg Project, tg Target) {
	t.Helper()
	if tg.Least.Filter != filterO3 || tg.Least.Progress == nil || math.Abs(*tg.Least.Progress-(4.4/5)*(4.4/5)) > 1e-9 || tg.Least.Unmeasured != 0 || tg.Least.Enough {
		t.Fatalf("least %+v", tg.Least)
	}
	if ha := tg.Goals[0]; ha.GoalProgress == nil || *ha.GoalProgress != 1 || ha.Enough {
		t.Fatalf("H-a past its default goal but still finishing on counts %+v", ha)
	}
	if o3 := tg.Goals[1]; o3.GoalProgress == nil || math.Abs(*o3.GoalProgress-(4.4/5)*(4.4/5)) > 1e-9 || o3.Enough {
		t.Fatalf("o3 %+v", o3)
	}
	if cyg.Least.Progress != nil || cyg.Least.Enough || cyg.Least.NotMeasured != NoGoalReason {
		t.Fatalf("cygnus least %+v", cyg.Least)
	}
}

func checkGarlicPlans(t *testing.T, tg Target) {
	t.Helper()
	if tg.Weakest.Filter != filterHa || tg.Weakest.Basis != BasisProvisional || math.Abs(tg.Novelty-(1-0.64)*0.8) > 1e-9 {
		t.Fatalf("a filter without its own goal row must follow its count like the plugin: novelty %v weakest %+v", tg.Novelty, tg.Weakest)
	}
	o3 := tg.Goals[1]
	if tg.Plans[0].GoalDriven || !tg.Plans[1].GoalDriven || tg.Plans[1].Complete || o3.Readiness == nil || o3.Readiness.State != goals.StateMeasured || !o3.Readiness.Open {
		t.Fatalf("plans %+v readiness %+v", tg.Plans, o3.Readiness)
	}
}

func TestSetName(t *testing.T) {
	t.Parallel()
	if SetName([]string{filterO3, "h-a", "H-a"}) != "O-III, h-a" || SetName(nil) != "No plans" {
		t.Fatal(SetName([]string{filterO3, "h-a", "H-a"}))
	}
}

func setNamed(t *testing.T, s *Snapshot, name string) ExposureSet {
	t.Helper()
	for _, set := range s.Sets {
		if set.Name == name {
			return set
		}
	}
	t.Fatalf("no set %q in %+v", name, s.Sets)
	return ExposureSet{}
}

func TestDeriveSetsFromProjects(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	s, err := Load(context.Background(), sched, appDB, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Sets) != 1 {
		t.Fatalf("%+v", s.Sets)
	}
	hoo := s.Sets[0]
	if hoo.Name != setHOO || hoo.Projects != 2 || hoo.Hint != "Used on 2 projects, e.g. Cygnis Loop, Garlic Nebula" {
		t.Fatalf("%+v", hoo)
	}
	if len(hoo.Items) != 2 || hoo.Items[0].Exposure != 600 || hoo.Items[0].Desired != 300 {
		t.Fatalf("%+v", hoo.Items)
	}
	if s.Defaults.Goal.SNR != goals.DefaultSNRGoal || s.Defaults.PanelDeficitWeight != s.GlobalWeights.Weights["Panel Deficit"] || len(s.Defaults.Goal.Depths) != 3 {
		t.Fatalf("%+v", s.Defaults)
	}
	for _, d := range s.Defaults.Goal.Depths {
		if d.Depth != goals.DefaultDepth(d.Filter) {
			t.Fatalf("%+v", d)
		}
	}
}

func TestNoveltyRarity(t *testing.T) {
	t.Parallel()
	if noveltyScore(0, 0) != 1 || noveltyScore(0.5, 2) != 0.4 || noveltyScore(1.2, 5) != 0 {
		t.Fatal("novelty")
	}
	if Rarity(&Season{NightsLeft: 10}) != 1 || Rarity(&Season{NightsLeft: 130}) != 0 || Rarity(&Season{OutOfSeason: true}) != 0 || Rarity(nil) != 0 {
		t.Fatal("rarity")
	}
}

func TestGoalDrivenPlansIgnoreDesired(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	if err := appDB.AutoMigrate(&app.Stack{}, &app.StackFrame{}); err != nil {
		t.Fatal(err)
	}
	panel2 := "Cygnis Loop Panel 2"
	st := app.Stack{Object: panel2, Filter: filterHa, Width: 100, Height: 100}
	if err := appDB.Create(&st).Error; err != nil {
		t.Fatal(err)
	}
	key := "reg"
	addSubs := func(n int) {
		for range n {
			var c int64
			appDB.Model(&app.StackFrame{}).Count(&c)
			if err := appDB.Create(&app.StackFrame{FrameID: int(c) + 1, StackID: &st.ID, Status: app.StackStatusAdded, Weight: 1, Exposure: 600, RegisteredKey: &key}).Error; err != nil {
				t.Fatal(err)
			}
		}
		st.Subs += n
		if err := appDB.Model(&st).UpdateColumn("subs", st.Subs).Error; err != nil {
			t.Fatal(err)
		}
	}
	addSubs(goals.MinSubs - 1)
	if err := sched.Exec(`update exposureplan set acquired = 400, accepted = 400 where "Id" = 42`).Error; err != nil {
		t.Fatal(err)
	}
	g := map[goals.Key]goals.Goal{
		{Object: panel2, Filter: filterHa}:    {Kind: goals.KindSNR, SNR: 10},
		{Object: cygPanel1, Filter: filterHa}: {Kind: goals.KindSNR, SNR: 5, PlateauStop: true},
	}
	load := func() (Target, Target) {
		s, err := Load(context.Background(), sched, appDB, Inputs{Goals: g})
		if err != nil {
			t.Fatal(err)
		}
		cyg, _ := s.Project(5)
		return cyg.Targets[0], cyg.Targets[1]
	}
	p1, p2 := load()
	ha := p2.Goals[0]
	if ha.Readiness == nil || ha.Readiness.State != goals.StateCollecting || ha.Readiness.StackSubs != goals.MinSubs-1 || !ha.Readiness.Open {
		t.Fatalf("collecting %+v", ha.Readiness)
	}
	if pl := p2.Plans[0]; !pl.GoalDriven || pl.Complete || pl.Percent != 0 || pl.Basis != BasisCollecting || pl.Accepted < pl.Desired ||
		pl.CountPercent != 100 || pl.CountBasis != BasisAccepted {
		t.Fatalf("a goal-driven plan past its desired count must stay open while collecting: %+v", pl)
	}
	if pl := p2.Plans[1]; pl.GoalDriven || pl.Complete || pl.Basis != BasisProvisional {
		t.Fatalf("O-III has no goal row and keeps its count: %+v", pl)
	}
	if pl := p1.Plans[0]; !pl.GoalDriven || !pl.Complete || pl.Percent != 100 || pl.Accepted >= pl.Desired {
		t.Fatalf("a goal met below the desired count completes the plan: %+v", pl)
	}
	addSubs(1)
	_, p2 = load()
	if pl := p2.Plans[0]; !pl.Complete || p2.Goals[0].Readiness.Open {
		t.Fatalf("at the stacker's minimum the plan waits for the measurement: %+v %+v", pl, p2.Goals[0].Readiness)
	}
}

func TestTwilightNameKeepsUnsetUnset(t *testing.T) {
	t.Parallel()
	if twilightName(nil) != nil {
		t.Error("an unset twilight level got a name")
	}
	for v, want := range map[int]string{0: "Nighttime", 1: "Astronomical", 2: "Nautical", 3: "Civil", 7: "Unknown level 7"} {
		if got := twilightName(&v); got == nil || *got != want {
			t.Errorf("%d: %v, want %s", v, got, want)
		}
	}
}

func TestLoadKeepsAnUnsetRotationUnset(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	s, err := Load(context.Background(), sched, appDB, Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	cyg, _ := s.Project(5)
	if r := cyg.Targets[0].Rotation; r == nil || *r != 0 {
		t.Errorf("a set rotation of 0 came back as %v", r)
	}
	if garlic, _ := s.Project(7); garlic.Targets[0].Rotation != nil {
		t.Errorf("an unset rotation came back as %v", *garlic.Targets[0].Rotation)
	}
}

func TestLoadShowsHowEachObjectIsLinked(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	const alias = "NGC 7635x"
	header := tslink.ObjectLink{Object: alias, TargetGUID: "g20", Frames: 3, Methods: []tslink.MethodCount{{Method: app.LinkHeader, Frames: 3}}}
	in := Inputs{ObjectsByGUID: map[string][]string{"g20": {alias}}, Links: map[string]tslink.ObjectLink{alias: header, garlicNebula: {Object: garlicNebula, TargetGUID: "other", Frames: 9}}}
	s, err := Load(context.Background(), sched, appDB, in)
	if err != nil {
		t.Fatal(err)
	}
	garlic, _ := s.Project(7)
	got := garlic.Targets[0].Links
	if len(got) != 2 || got[0].Object != garlicNebula || got[0].Frames != 0 || got[0].Methods[0].Method != tslink.LinkTargetName ||
		got[1].Object != alias || got[1].Frames != 3 || got[1].Methods[0].Method != app.LinkHeader {
		t.Errorf("links %+v", got)
	}
}

func TestAppInputsLoadsTargetsOnce(t *testing.T) {
	t.Parallel()
	sched, appDB := testDBs(t)
	if err := appDB.AutoMigrate(&app.Frame{}, &app.FrameTarget{}); err != nil {
		t.Fatal(err)
	}
	if err := appDB.Create(&app.Frame{Key: "k", ETag: "e", Type: "LIGHT", Object: garlicNebula}).Error; err != nil {
		t.Fatal(err)
	}
	loads := 0
	if err := sched.Callback().Row().After("gorm:row").Register("count:targets", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "JOIN project ON target.projectid") {
			loads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := sched.Callback().Query().After("gorm:query").Register("count:targets", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "JOIN project ON target.projectid") {
			loads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	in, err := AppInputs(context.Background(), appDB, sched)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.ObjectsByGUID[in.Links[garlicNebula].TargetGUID]) != 1 || in.Links[garlicNebula].TargetGUID == "" {
		t.Errorf("inputs %+v", in)
	}
	if loads != 1 {
		t.Errorf("loaded Target Scheduler's targets %d times", loads)
	}
}
