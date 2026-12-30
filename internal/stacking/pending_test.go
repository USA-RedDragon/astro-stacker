package stacking

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/goals"
	"github.com/USA-RedDragon/astro-stacker/internal/imagedata"
	"github.com/USA-RedDragon/astro-stacker/internal/siril"
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"github.com/glebarez/sqlite"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"gorm.io/gorm"
)

type pendingMasterObjects struct {
	mu       sync.Mutex
	files    map[string][]byte
	puts     int
	failFrom int
}

func (s *pendingMasterObjects) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}
	res.Header.Set("ETag", `"fixture-etag"`)
	res.Header.Set("Last-Modified", time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat))
	switch r.Method {
	case http.MethodPut:
		if s.failFrom > 0 && s.puts+1 >= s.failFrom {
			res.StatusCode = http.StatusForbidden
			res.Body = io.NopCloser(strings.NewReader(`<Error><Code>AccessDenied</Code><Message>fixture PUT blocked</Message></Error>`))
			return res, nil
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		s.files[r.URL.Path] = b
		s.puts++
	case http.MethodGet, http.MethodHead:
		b, ok := s.files[r.URL.Path]
		if !ok {
			return nil, fmt.Errorf("missing fixture object %s", r.URL.Path)
		}
		res.ContentLength = int64(len(b))
		res.Header.Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			res.Body = io.NopCloser(bytes.NewReader(b))
		}
	default:
		return nil, fmt.Errorf("unexpected fixture request %s %s", r.Method, r.URL.Path)
	}
	return res, nil
}

const (
	pendingInitialRevision = "initial-revision"
	pendingFixtureBucket   = "stacker-fixture"
	pendingFixtureSize     = 32
)

type pendingMasterFixture struct {
	p         *Pipeline
	db, sched *gorm.DB
	st        app.Stack
	oldKey    string
	root      string
	store     *pendingMasterObjects
	pixels    []float32
	add       func(int)
}

func newPendingMasterFixture(t *testing.T) pendingMasterFixture {
	t.Helper()
	db, sched := pendingDB(t), pendingDB(t)
	if err := db.AutoMigrate(&app.Stack{}, &app.StackFrame{}, &app.Frame{}, &app.FrameTarget{}, &app.TargetReference{}, &app.GoalMeasurement{}, &app.Cover{}); err != nil {
		t.Fatal(err)
	}
	const object, filter = "Fixture", "Luminance"
	for _, sql := range []string{
		`CREATE TABLE project ("Id" INTEGER PRIMARY KEY, guid TEXT, name TEXT, "isMosaic" INTEGER, minimumaltitude REAL)`,
		`INSERT INTO project VALUES (1, 'fixture-project', 'Fixture', 0, 30)`,
		`CREATE TABLE target ("Id" INTEGER PRIMARY KEY, guid TEXT, name TEXT, projectid INTEGER, active INTEGER, ra REAL, dec REAL, rotation REAL)`,
		`INSERT INTO target VALUES (1, 'fixture-guid', 'Fixture', 1, 1, 0, 0, 0)`,
		`CREATE TABLE ts_goal_progress (target_guid TEXT, filter TEXT, snr REAL, depth REAL, progress REAL, achieved_value REAL,
			effective_hours REAL, hours_needed REAL, gain_per_hour_pct REAL, plateau INTEGER, low_confidence INTEGER, done INTEGER, measured_at DATETIME)`,
		`INSERT INTO ts_goal_progress VALUES ('fixture-guid', 'Luminance', 8, 25, 1, 8, 10, 0, 4, 1, 0, 1, '2026-12-30 00:00:00')`,
		`CREATE TRIGGER scheduler_unavailable BEFORE UPDATE ON ts_goal_progress BEGIN SELECT RAISE(ABORT, 'scheduler unavailable'); END`,
	} {
		if err := sched.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	root := "/" + pendingFixtureBucket + "/"
	oldKey := "stacks/Fixture/Luminance/master.fit"
	st := app.Stack{Object: object, Filter: filter, Subs: 1, MasterKey: &oldKey, MasterRevision: pendingInitialRevision, GoalInputsDirty: true}
	if err := db.Create(&st).Error; err != nil {
		t.Fatal(err)
	}
	m := app.GoalMeasurement{Object: object, Filter: filter, StackID: st.ID, MasterRevision: st.MasterRevision, TargetGUID: "fixture-guid", SNR: 8}
	if err := db.Create(&m).Error; err != nil {
		t.Fatal(err)
	}

	pixels := make([]float32, pendingFixtureSize*pendingFixtureSize)
	for i := range pixels {
		pixels[i] = 0.1 + float32(i%83)/5000
	}
	var fits bytes.Buffer
	if err := imagedata.WriteFITS(&fits, pendingFixtureSize, pendingFixtureSize, 1, pixels, nil); err != nil {
		t.Fatal(err)
	}
	store := &pendingMasterObjects{files: map[string][]byte{root + oldKey: []byte("original master")}}
	add := func(id int) {
		t.Helper()
		key := fmt.Sprintf("registered/sub%d.fit", id)
		store.files[root+key] = fits.Bytes()
		if err := db.Create(&app.Frame{ID: id, Key: key, Object: object, Filter: filter}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&app.StackFrame{FrameID: id, StackID: &st.ID, Status: app.StackStatusAdded,
			RegisteredKey: &key, Exposure: 300, Weight: 1, Score: 1}).Error; err != nil {
			t.Fatal(err)
		}
	}
	add(1)
	add(2)
	client, err := minio.New("fixture.invalid", &minio.Options{Transport: store, Secure: true, Creds: credentials.NewStaticV4("fixture-access", "fixture-secret", ""),
		Region: "us-east-1", BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(client, "unused", pendingFixtureBucket, db, sched, siril.Runner{}, t.TempDir(), DefaultPipelineOptions())
	pub := &goals.Publisher{App: db, Sched: sched, Mode: goals.PublishOn}
	p.CommitMaster = pub.MasterChange
	return pendingMasterFixture{p: p, db: db, sched: sched, st: st, oldKey: oldKey, root: root, store: store, pixels: pixels, add: add}
}

func TestPendingMasterRecoversAfterSchedulerOutage(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newPendingMasterFixture(t)
	p, db, sched, st, store := f.p, f.db, f.sched, f.st, f.store
	acc := NewAccumulator(pendingFixtureSize, pendingFixtureSize)
	for range 2 {
		if _, err := acc.Add(f.pixels, 300, 1, p.opts.Stack); err != nil {
			t.Fatal(err)
		}
	}
	candidate := st
	commitErr := p.publish(ctx, &candidate, acc)
	if store.puts != 0 || string(store.files[f.root+f.oldKey]) != "original master" {
		t.Fatal("a refused commit wrote a master object")
	}
	if commitErr == nil || !strings.Contains(commitErr.Error(), "scheduler unavailable") {
		t.Fatalf("expected scheduler withdrawal failure, got %v", commitErr)
	}
	var persisted app.Stack
	if err := db.First(&persisted, st.ID).Error; err != nil || persisted.Subs != 1 || persisted.MasterRevision != pendingInitialRevision || !persisted.GoalInputsDirty {
		t.Fatalf("refused commit changed published metadata: %+v %v", persisted, err)
	}
	f.add(3) // ingestion can continue while publication is unavailable
	if err := sched.Exec("DROP TRIGGER scheduler_unavailable").Error; err != nil {
		t.Fatal(err)
	}
	store.failFrom = 2
	if err := p.retryPendingMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&persisted, st.ID).Error; err != nil || persisted.MasterRevision != pendingInitialRevision || !persisted.GoalInputsDirty || store.puts != 1 {
		t.Fatalf("a partial upload advanced the app revision or cleared pending: %+v puts=%d %v", persisted, store.puts, err)
	}
	var visible int64
	if err := goals.CurrentMeasurements(db).Count(&visible).Error; err != nil || visible != 0 {
		t.Fatalf("an incomplete output exposed metrics: %d %v", visible, err)
	}
	store.failFrom = 0
	if err := p.retryPendingMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&persisted, st.ID).Error; err != nil || persisted.Subs != 3 || persisted.MasterRevision == pendingInitialRevision || persisted.GoalInputsDirty {
		t.Fatalf("retry did not commit all durable inputs: %+v %v", persisted, err)
	}
	var live int64
	if err := sched.Table(goals.ProgressTable).Where("snr IS NOT NULL OR depth IS NOT NULL OR done <> 0 OR measured_at IS NOT NULL").Count(&live).Error; err != nil || live != 0 {
		t.Fatalf("scheduler still has stale metrics: %d %v", live, err)
	}
	master := store.files[f.root+*persisted.MasterKey]
	if im, err := imagedata.Decode(master); err != nil || im.W != pendingFixtureSize || im.H != pendingFixtureSize {
		t.Fatalf("could not read recovered master: %v", err)
	}
	assertPendingRegisteredInputs(t, db, st.ID)
}

func assertPendingRegisteredInputs(t *testing.T, db *gorm.DB, stackID int) {
	t.Helper()
	var added int64
	if err := db.Model(&app.StackFrame{}).Where("stack_id = ? AND status = ? AND registered_key IS NOT NULL", stackID, app.StackStatusAdded).
		Count(&added).Error; err != nil || added != 3 {
		t.Fatalf("registered inputs were lost: %d %v", added, err)
	}
}

func pendingDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}
