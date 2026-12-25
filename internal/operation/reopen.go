package operation

import (
	"context"
	"errors"
	"os"
	"syscall"

	"github.com/yaojingang/geoflow-updater/internal/update"
)

type reopener interface {
	PreviewReopen(context.Context, string) (update.ReopenPlan, error)
	Reopen(context.Context, string, string) (update.ReopenPlan, error)
}

// PreviewReopen and Reopen are host commands. They run in the caller under the
// instance lock and leave the last operation in place, because Core only reads
// a fixed set of operation kinds. The recovery control keeps their evidence.
func (manager *Manager) PreviewReopen(ctx context.Context, id string) (update.ReopenPlan, error) {
	return manager.reopen(ctx, id, func(ctx context.Context, deployment reopener) (update.ReopenPlan, error) {
		return deployment.PreviewReopen(ctx, id)
	})
}

func (manager *Manager) Reopen(ctx context.Context, id, planSHA256 string) (update.ReopenPlan, error) {
	return manager.reopen(ctx, id, func(ctx context.Context, deployment reopener) (update.ReopenPlan, error) {
		return deployment.Reopen(ctx, id, planSHA256)
	})
}

func (manager *Manager) reopen(ctx context.Context, id string, run func(context.Context, reopener) (update.ReopenPlan, error)) (update.ReopenPlan, error) {
	if !instanceIDPattern.MatchString(id) {
		return update.ReopenPlan{}, errors.New("managed instance identifier is invalid")
	}
	deployment, ok := manager.Deployment.(reopener)
	if !ok {
		return update.ReopenPlan{}, errors.New("reopening a restored site is unavailable")
	}
	lock, err := manager.acquireLock(id)
	if err != nil {
		return update.ReopenPlan{}, err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); _ = lock.Close() }()
	if err := manager.repairAdmissions(id); err != nil {
		return update.ReopenPlan{}, err
	}
	current, err := manager.Current(id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return update.ReopenPlan{}, err
	}
	if err == nil && (current.Status == StatusQueued || current.Status == StatusRunning || current.Status == StatusRecoveryRequired) {
		return update.ReopenPlan{}, errors.New("the last operation has not finished recovery; wait for it or run a new rollback first")
	}
	ctx, cancel := context.WithTimeout(ctx, manager.operationTimeout())
	defer cancel()
	return run(ctx, deployment)
}
