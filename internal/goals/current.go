package goals

import (
	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"gorm.io/gorm"
)

// CurrentMeasurements limits a query to measurements tied to the corresponding
// published master. Legacy rows have no stamp, so they must be measured again.
func CurrentMeasurements(db *gorm.DB) *gorm.DB {
	return db.Model(&app.GoalMeasurement{}).Where(`EXISTS (
		SELECT 1 FROM stacks s WHERE s.id = goal_measurements.stack_id
		AND s.object = goal_measurements.object AND s.filter = goal_measurements.filter
		AND s.subs > 0 AND s.subs = goal_measurements.subs_total AND s.goal_inputs_dirty IS NOT TRUE
		AND s.master_revision = goal_measurements.master_revision)`)
}

// CurrentMasks applies the same revision fence when reading the associated mask.
func CurrentMasks(db *gorm.DB) *gorm.DB {
	return db.Model(&app.GoalMask{}).Where(`EXISTS (
		SELECT 1 FROM stacks s WHERE s.id = goal_masks.stack_id
		AND s.object = goal_masks.object AND s.filter = goal_masks.filter
		AND s.subs > 0 AND s.goal_inputs_dirty IS NOT TRUE AND s.master_revision = goal_masks.master_revision)`)
}
