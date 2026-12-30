// Package goalstest seeds coherent master/measurement fixtures for tests.
package goalstest

import (
	"testing"

	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"gorm.io/gorm"
)

func Master(t testing.TB, db *gorm.DB, object, filter string, subs int) app.Stack {
	t.Helper()
	var s app.Stack
	if err := db.Where(&app.Stack{Object: object, Filter: filter}).Attrs(app.Stack{Subs: subs}).FirstOrCreate(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

func Measurements(t testing.TB, db *gorm.DB, measurements ...app.GoalMeasurement) {
	t.Helper()
	for i := range measurements {
		m := &measurements[i]
		s := Master(t, db, m.Object, m.Filter, max(1, m.Subs, m.SubsTotal))
		m.StackID, m.MasterRevision, m.SubsTotal = s.ID, s.MasterRevision, s.Subs
	}
	if err := db.Create(&measurements).Error; err != nil {
		t.Fatal(err)
	}
}
