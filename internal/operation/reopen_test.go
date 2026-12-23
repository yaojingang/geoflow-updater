package operation

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/yaojingang/geoflow-updater/internal/update"
)

type reopeningDeployment struct{ fakeDeployment }

func (d *reopeningDeployment) PreviewReopen(context.Context, string) (update.ReopenPlan, error) {
	d.record("preview-reopen")
	return update.ReopenPlan{SchemaVersion: 1}, nil
}
func (d *reopeningDeployment) Reopen(_ context.Context, _, digest string) (update.ReopenPlan, error) {
	d.record("reopen:" + digest)
	return update.ReopenPlan{SchemaVersion: 1}, nil
}

func TestReopenRunsAloneAndOnlyAfterRecoveryFinished(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status  Status
		allowed bool
	}{{"", true}, {StatusSucceeded, true}, {StatusRolledBack, true}, {StatusFailed, true}, {StatusQueued, false}, {StatusRunning, false}, {StatusRecoveryRequired, false}} {
		deployment := &reopeningDeployment{}
		manager := &Manager{StateDir: t.TempDir(), Deployment: deployment}
		if tc.status != "" {
			if err := manager.save(&Operation{SchemaVersion: 1, ID: "20260827T123456.000000000Z-0011223344556677", InstanceID: "primary", Kind: KindRollback, Status: tc.status}); err != nil {
				t.Fatal(err)
			}
		}
		_, previewErr := manager.PreviewReopen(ctx, "primary")
		_, applyErr := manager.Reopen(ctx, "primary", "digest")
		if (previewErr == nil) != tc.allowed || (applyErr == nil) != tc.allowed || (len(deployment.snapshotCalls()) == 2) != tc.allowed {
			t.Fatalf("%q: preview=%v apply=%v calls=%v", tc.status, previewErr, applyErr, deployment.snapshotCalls())
		}
		if tc.status != "" {
			if current, err := manager.Current("primary"); err != nil || current.Status != tc.status || current.Kind != KindRollback {
				t.Fatalf("reopen replaced the operation Core reads: %+v %v", current, err)
			}
		} else if _, err := manager.Current("primary"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reopen created an operation: %v", err)
		}
	}
	deployment := &reopeningDeployment{}
	manager := &Manager{StateDir: t.TempDir(), Deployment: deployment}
	lock, err := manager.acquireLock("primary")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := manager.Reopen(ctx, "primary", "digest"); !errors.Is(err, ErrActive) || len(deployment.snapshotCalls()) != 0 {
		t.Fatalf("reopened beside another operation: %v", err)
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if _, err := manager.Reopen(ctx, "../primary", "digest"); err == nil {
		t.Fatal("accepted an unsafe instance")
	}
}
