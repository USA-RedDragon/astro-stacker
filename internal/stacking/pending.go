package stacking

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/USA-RedDragon/astro-stacker/internal/store/models/app"
	"gorm.io/gorm"
)

const pendingMasterRetry = 30 * time.Second

type masterPublicationError struct{ err error }

func (e *masterPublicationError) Error() string { return e.err.Error() }
func (e *masterPublicationError) Unwrap() error { return e.err }

type masterResetError struct{ err error }

func (e *masterResetError) Error() string { return e.err.Error() }
func (e *masterResetError) Unwrap() error { return e.err }

func (p *Pipeline) runPendingMasters(ctx context.Context) {
	for !p.stopping(ctx) {
		if err := p.retryPendingMasters(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("Could not retry pending masters", "error", err)
		}
		if !p.pause(ctx, pendingMasterRetry) {
			return
		}
	}
}

func (p *Pipeline) retryPendingMasters(ctx context.Context) error {
	var pending []app.Stack
	if err := p.db.WithContext(ctx).Select("id", "object").Where("goal_inputs_dirty = ?", true).
		Where(`EXISTS (SELECT 1 FROM stack_frames sf WHERE sf.stack_id = stacks.id AND sf.status = ? AND sf.registered_key IS NOT NULL)`, app.StackStatusAdded).
		Where(`NOT EXISTS (SELECT 1 FROM stack_frames sf WHERE sf.stack_id = stacks.id AND sf.status = ?)`, app.StackStatusRecalibrate).
		Order("id").Find(&pending).Error; err != nil {
		return err
	}
	for _, s := range pending {
		if p.stopping(ctx) {
			break
		}
		if err := p.retryPendingMaster(ctx, s); err != nil && ctx.Err() == nil {
			slog.Warn("Master publication still pending", "object", s.Object, "stack_id", s.ID, "error", err)
		}
	}
	return nil
}

func (p *Pipeline) retryPendingMaster(ctx context.Context, candidate app.Stack) error {
	if !p.hold(candidate.Object) {
		return nil
	}
	defer p.release(candidate.Object)
	defer p.finished(candidate.Object)
	var stack app.Stack
	err := p.db.WithContext(ctx).Where("id = ? AND goal_inputs_dirty = ?", candidate.ID, true).Take(&stack).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Don't rebuild a whole accumulator while the scheduler cannot withdraw
	// its previous progress. The final publication checks again before writing.
	if err := p.commitMaster(ctx, stack.Object, stack.Filter, func() error { return nil }); err != nil {
		return err
	}
	return p.rebuildMaster(ctx, &stack)
}
