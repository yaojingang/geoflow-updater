package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/update"
)

type reopenOperations struct {
	OperationController
	plan    update.ReopenPlan
	err     error
	applied string
}

func (fake *reopenOperations) PreviewReopen(context.Context, string) (update.ReopenPlan, error) {
	return fake.plan, fake.err
}
func (fake *reopenOperations) Reopen(_ context.Context, _ string, digest string) (update.ReopenPlan, error) {
	fake.applied = digest
	return fake.plan, fake.err
}

func reopenPlanFixture() update.ReopenPlan {
	ids := make([]int64, 25)
	for index := range ids {
		ids[index] = int64(index + 100)
	}
	plan := update.ReopenPlan{SchemaVersion: 1, InstanceID: "primary", Epoch: strings.Repeat("a", 32), RecoveryPointID: "20260827T123456Z-1234abcd", Version: "3.3.1", QuarantinedQueue: 3,
		RecoveryPointAt: time.Date(2026, 8, 27, 12, 34, 56, 0, time.UTC), RestoredAt: time.Date(2026, 8, 28, 1, 2, 3, 0, time.UTC),
		Actions: []update.ReopenItems{{Name: "pause_tasks", IDs: []int64{4, 9}}, {Name: "fail_deliveries", IDs: ids}, {Name: "fail_topic_runs", IDs: []int64{}}},
		Checks:  []update.ReopenItems{{Name: "manual_publications", IDs: []int64{3}}}}
	plan.PlanSHA256 = plan.Digest()
	return plan
}

func TestReopenPreviewShowsWhatAPersonHasToCheck(t *testing.T) {
	fake := &reopenOperations{plan: reopenPlanFixture()}
	var out, errs bytes.Buffer
	app := App{Stdout: &out, Stderr: &errs, Operations: fake}
	if code := app.Run(context.Background(), []string{"reopen", "--dry-run"}); code != 0 || fake.applied != "" {
		t.Fatalf("code=%d errors=%s", code, errs.String())
	}
	text := out.String()
	for _, want := range []string{"3.3.1", "2026-08-27 12:34:56 UTC", "2026-08-28 01:02:03 UTC", "check your channels", "stay hidden: 3", "2 content tasks to pause", ": 4, 9\n",
		"25 unfinished deliveries", "119, and 5 more", "1 manual publications still open", "Nothing has changed yet", "reopen --plan-sha256 " + fake.plan.PlanSHA256} {
		if !strings.Contains(text, want) {
			t.Errorf("preview misses %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "topic runs") {
		t.Errorf("preview lists empty work:\n%s", text)
	}
	out.Reset()
	if code := app.Run(context.Background(), []string{"reopen", "--dry-run", "--json"}); code != 0 {
		t.Fatal(errs.String())
	}
	var decoded update.ReopenPlan
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || decoded.Digest() != fake.plan.PlanSHA256 || len(decoded.Actions[1].IDs) != 25 {
		t.Fatalf("JSON preview differs: %v %s", err, out.String())
	}
}

func TestReopenAppliesOnlyAnExactPreview(t *testing.T) {
	plan := reopenPlanFixture()
	for _, args := range [][]string{{}, {"--plan-sha256", "short"}, {"--dry-run", "--plan-sha256", plan.PlanSHA256}, {"--plan-sha256", strings.ToUpper(plan.PlanSHA256)}, {"--dry-run", "extra"}} {
		fake := &reopenOperations{plan: plan}
		var out, errs bytes.Buffer
		if code := (App{Stdout: &out, Stderr: &errs, Operations: fake}).Run(context.Background(), append([]string{"reopen"}, args...)); code != 2 || fake.applied != "" {
			t.Fatalf("%v: code=%d applied=%q", args, code, fake.applied)
		}
	}
	fake := &reopenOperations{plan: plan}
	var out, errs bytes.Buffer
	app := App{Stdout: &out, Stderr: &errs, Operations: fake}
	if code := app.Run(context.Background(), []string{"reopen", "--plan-sha256", plan.PlanSHA256}); code != 0 || fake.applied != plan.PlanSHA256 {
		t.Fatalf("code=%d errors=%s", code, errs.String())
	}
	if text := out.String(); !strings.Contains(text, "open for writes") || strings.Contains(text, "Nothing has changed") {
		t.Fatalf("unclear result: %s", text)
	}
	out.Reset()
	fake.err = errors.New("the reopening plan changed after preview")
	if code := app.Run(context.Background(), []string{"reopen", "--plan-sha256", plan.PlanSHA256}); code != 1 || out.Len() != 0 || !strings.Contains(errs.String(), "changed after preview") {
		t.Fatalf("code=%d output=%s errors=%s", code, out.String(), errs.String())
	}
}
