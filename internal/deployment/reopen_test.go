package deployment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/doctor"
	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
	"github.com/yaojingang/geoflow-updater/internal/recovery"
	"github.com/yaojingang/geoflow-updater/internal/recoverycontrol"
	"github.com/yaojingang/geoflow-updater/internal/update"
	"gopkg.in/yaml.v3"
)

// reopenHost is a restored 3.3.1 site whose Docker calls are recorded.
type reopenHost struct {
	t        *testing.T
	service  *Service
	config   instance.Config
	tx       releaseTransaction
	epoch    string
	rows     string
	queues   string
	commands []string
	fail     string
	started  string
	missing  string
	names    map[string]string
	readOnly bool
	returned bool
	applied  int
}

const stoppedBeforePoint = "2026-09-01T00:00:00Z"

func newReopenHost(t *testing.T, version, transaction string, checkpoint bool) *reopenHost {
	t.Helper()
	service, config, _, tx := recoveryTopologyFixture(t)
	config.Version = version
	encoded, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(service.instanceDirectory(config.ID), "instance.yml"), encoded)
	tx.Strategy, tx.Stage, tx.TrafficOpened, tx.LayoutStarted, tx.Source = managed.StrategyMaintenance, "upgrade", false, false, config
	host := &reopenHost{t: t, service: service, config: config, tx: tx, rows: strings.Repeat("7", 64), queues: `[["default",["queue",-1]]]`,
		started: stoppedBeforePoint, names: map[string]string{}}
	if transaction != tx.OperationID {
		host.tx.UnchangedRestore = transaction
	}
	host.save()
	service.Runner = host
	service.Doctor = fixedDiagnostician{report: doctor.Report{Status: doctor.StatusPass}}
	service.Recoveries = &topologyRecoveryStore{point: recovery.Point{ID: tx.RecoveryPointID, Deployment: &config, CreatedAt: time.Date(2026, 9, 9, 1, 0, 0, 0, time.UTC)}, restore: func() error { return nil }}
	control := service.recoveryControl()
	digest := strings.Repeat("a", 64)
	if checkpoint {
		if _, err := control.Initialize(config.ID); err != nil {
			t.Fatal(err)
		}
		if err := control.CaptureCheckpoint(config.ID, tx.RecoveryPointID, tx.OperationID, digest); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := control.Begin(config.ID, tx.RecoveryPointID, transaction, digest); err != nil {
		t.Fatal(err)
	}
	a, err := control.Restored(config.ID, transaction)
	if err != nil {
		t.Fatal(err)
	}
	host.epoch = a.State.Epoch
	writeTest(t, filepath.Join(host.evidence(), "archives.json"), []byte("{}"))
	return host
}

func (h *reopenHost) evidence() string {
	return filepath.Join(h.service.StateDir, "recovery-control", h.config.ID, "quarantine", h.epoch)
}

func (h *reopenHost) save() {
	h.t.Helper()
	if err := h.service.saveTransaction(&h.tx); err != nil {
		h.t.Fatal(err)
	}
}

func (h *reopenHost) redis() string {
	return `{"schema_version":1,"status":"pass","epoch":"` + h.epoch + `","entries":` + h.queues + `}`
}

// hold finishes the read-only state that a released updater leaves behind.
func (h *reopenHost) hold() {
	h.t.Helper()
	control := h.service.recoveryControl()
	a, err := control.Read(h.config.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := control.RecordPreparation(h.config.ID, *a.State.TransactionID, strings.Repeat("b", 64)); err != nil {
		h.t.Fatal(err)
	}
	if err := h.service.quarantineRedis(context.Background(), h.config, a); err != nil {
		h.t.Fatal(err)
	}
	if _, err := control.OpenHTTP(h.config.ID, *a.State.TransactionID); err != nil {
		h.t.Fatal(err)
	}
	h.commands = nil
}

func (h *reopenHost) phase() string {
	h.t.Helper()
	a, err := h.service.recoveryControl().Read(h.config.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return a.State.Phase
}

func (h *reopenHost) ran(part string) int {
	count := 0
	for _, command := range h.commands {
		if strings.Contains(command, part) {
			count++
		}
	}
	return count
}

func (h *reopenHost) Run(_ context.Context, _ io.Reader, out io.Writer, _ string, args ...string) error {
	command := strings.Join(args, " ")
	h.commands = append(h.commands, command)
	if h.fail != "" && strings.Contains(command, h.fail) {
		return errors.New("interrupted at " + h.fail)
	}
	switch {
	case isRecoveryInspect(args):
		_, _ = io.WriteString(out, recoveryInspectFixture)
	case strings.Contains(command, "/run/geoflow-recovery-redis.php"):
		if strings.HasSuffix(command, " return") {
			h.returned = true
		}
		_, _ = io.WriteString(out, h.redis())
	case strings.Contains(command, "/run/geoflow-recovery-reopen.php"):
		if h.phase() != "http_ready" {
			h.t.Error("the database rules ran outside the read-only phase")
		}
		if strings.Contains(command, " apply ") {
			if !strings.HasSuffix(command, " "+h.rows) {
				h.t.Errorf("rules ran without the reviewed rows: %s", command)
			}
			h.applied++
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"schema_version": 1, "status": "pass", "epoch": h.epoch, "rows_sha256": h.rows,
			"actions": []update.ReopenItems{{Name: "pause_tasks", IDs: []int64{4, 9}}}, "checks": []update.ReopenItems{{Name: "manual_publications", IDs: []int64{3}}}})
	case strings.Contains(command, "artisan up"):
		if h.phase() != "ready" && !h.readOnly {
			h.t.Error("the site left maintenance before it was reopened")
		}
	case strings.Contains(command, "ps --all --quiet"):
		_, names, _ := strings.Cut(command, "ps --all --quiet")
		for _, name := range strings.Fields(names) {
			if name != h.missing && h.missing != "all" {
				sum := sha256.Sum256([]byte(name))
				h.names[hex.EncodeToString(sum[:])] = name
				_, _ = io.WriteString(out, hex.EncodeToString(sum[:])+"\n")
			}
		}
	case strings.Contains(command, "{{.State.StartedAt}}"):
		_, _ = io.WriteString(out, h.started+" "+h.names[args[len(args)-1]]+"\n")
	case strings.Contains(command, "{{.State.ExitCode}}"):
		_, _ = io.WriteString(out, "false|0|false")
	case strings.Contains(command, "inspect"):
		_, _ = io.WriteString(out, "false")
	}
	return nil
}

func TestFailedUpdateReturnsAnUnchangedSiteToService(t *testing.T) {
	host := newReopenHost(t, "3.1.0", "interrupted-switch", true)
	if err := host.service.Resume(context.Background(), host.config.ID); err != nil {
		t.Fatal(err)
	}
	if host.phase() != "ready" {
		t.Fatal("unchanged site stayed read-only")
	}
	if host.ran("--phase=prepare") != 0 || host.ran("geoflow-recovery-redis.php") != 0 || host.ran("geoflow-recovery-reopen.php") != 0 {
		t.Fatalf("an unchanged site was rewritten: %v", host.commands)
	}
	if host.ran("queue") == 0 || host.ran("scheduler") == 0 {
		t.Fatal("background services did not return")
	}
	record, err := host.service.recoveryControl().Reopening(host.config.ID, host.epoch)
	if err != nil || record.Reason != recoverycontrol.SourceUnchanged {
		t.Fatalf("missing reopening evidence: %+v %v", record, err)
	}
	if tx, err := host.service.readTransaction(host.config.ID); err != nil || !tx.SourceReopened {
		t.Fatalf("journal still claims unchanged data: %v", err)
	}
}

func TestOnlyCompleteEvidenceCountsAsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		explicit   bool
		checkpoint bool
		change     func(*releaseTransaction)
		want       bool
	}{
		{name: "automatic restore before traffic", checkpoint: true, want: true},
		{name: "automatic restore after its resume boundary", checkpoint: true, change: func(tx *releaseTransaction) { tx.TrafficOpened = true }, want: true},
		{name: "explicit restore of an interrupted update", explicit: true, checkpoint: true, want: true},
		{name: "explicit restore by an older updater", explicit: true, checkpoint: true, change: func(tx *releaseTransaction) { tx.UnchangedRestore = "" }},
		{name: "evidence of an earlier explicit restore", explicit: true, checkpoint: true, change: func(tx *releaseTransaction) { tx.UnchangedRestore = "earlier-restore" }},
		{name: "automatic restore after a manual start", checkpoint: true, change: func(tx *releaseTransaction) { tx.SourceReopened = true }},
		{name: "explicit restore after traffic", explicit: true, checkpoint: true, change: func(tx *releaseTransaction) { tx.TrafficOpened = true }},
		{name: "explicit restore after the site ran again", explicit: true, checkpoint: true, change: func(tx *releaseTransaction) { tx.SourceReopened = true }},
		{name: "no checkpoint", explicit: true},
		{name: "online update", checkpoint: true, change: func(tx *releaseTransaction) { tx.Strategy = managed.StrategyOnline }},
		{name: "another recovery point", checkpoint: true, change: func(tx *releaseTransaction) { tx.RecoveryPointID = "20260908T010000Z-5678abcd" }},
		{name: "unrecorded recovery point", checkpoint: true, change: func(tx *releaseTransaction) { tx.RecoveryPointID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transaction := "interrupted-switch"
			if tc.explicit {
				transaction = "explicit-restore"
			}
			host := newReopenHost(t, "3.3.1", transaction, tc.checkpoint)
			if tc.change != nil {
				tc.change(&host.tx)
				host.save()
			}
			a, err := host.service.recoveryControl().Read(host.config.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := host.service.sourceUnchanged(host.config.ID, a)
			if err != nil || got != tc.want {
				t.Fatalf("unchanged=%v want=%v error=%v", got, tc.want, err)
			}
		})
	}
	host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
	if err := os.Remove(host.service.transactionPath(host.config.ID)); err != nil {
		t.Fatal(err)
	}
	a, _ := host.service.recoveryControl().Read(host.config.ID)
	if got, err := host.service.sourceUnchanged(host.config.ID, a); got || err != nil {
		t.Fatalf("missing journal: unchanged=%v error=%v", got, err)
	}
}

func TestAPointThatReturnedToServiceNeverCountsAsUnchangedAgain(t *testing.T) {
	host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
	if err := host.service.Resume(context.Background(), host.config.ID); err != nil {
		t.Fatal(err)
	}
	// An older updater restores the same point again and drops the newer fields.
	host.tx.TrafficOpened, host.tx.SourceReopened, host.tx.UnchangedRestore = false, false, "second-restore"
	host.save()
	control := host.service.recoveryControl()
	if _, err := control.Begin(host.config.ID, host.tx.RecoveryPointID, "second-restore", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	a, err := control.Restored(host.config.ID, "second-restore")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := host.service.sourceUnchanged(host.config.ID, a); got || err != nil {
		t.Fatalf("unchanged=%v error=%v", got, err)
	}
}

func TestExplicitRestoreRecordsWhatTheContainersShow(t *testing.T) {
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	for name, tc := range map[string]struct {
		started  string
		missing  string
		change   func(*releaseTransaction)
		claimed  bool
		reopened bool
	}{
		"stopped since the update":  {started: stoppedBeforePoint, claimed: true},
		"started by hand":           {started: later, reopened: true},
		"unreadable start time":     {started: "unknown", reopened: true},
		"one container is gone":     {started: stoppedBeforePoint, missing: "scheduler"},
		"every container is gone":   {started: stoppedBeforePoint, missing: "all"},
		"another recovery point":    {started: stoppedBeforePoint, change: func(tx *releaseTransaction) { tx.RecoveryPointID = "20260908T010000Z-5678abcd" }},
		"traffic already opened":    {started: stoppedBeforePoint, change: func(tx *releaseTransaction) { tx.TrafficOpened = true }},
		"an online update":          {started: stoppedBeforePoint, change: func(tx *releaseTransaction) { tx.Strategy = managed.StrategyOnline }},
		"no checkpoint of its own":  {started: stoppedBeforePoint, change: func(tx *releaseTransaction) { tx.OperationID = "another-update" }},
		"the site already returned": {started: stoppedBeforePoint, change: func(tx *releaseTransaction) { tx.SourceReopened = true }, reopened: true},
	} {
		t.Run(name, func(t *testing.T) {
			host := newReopenHost(t, "3.3.1", "earlier-restore", true)
			point := host.tx.RecoveryPointID
			if tc.change != nil {
				tc.change(&host.tx)
				host.save()
			}
			host.started, host.missing = tc.started, tc.missing
			tx, err := host.service.readTransaction(host.config.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := host.service.recordRestoreEvidence(context.Background(), &tx, recovery.RestoreRequest{PointID: point, TransactionID: "this-restore"}); err != nil {
				t.Fatal(err)
			}
			saved, err := host.service.readTransaction(host.config.ID)
			if err != nil || (saved.UnchangedRestore == "this-restore") != tc.claimed || saved.UnchangedRestore == "earlier-restore" || saved.SourceReopened != tc.reopened {
				t.Fatalf("claim=%q reopened=%v error=%v", saved.UnchangedRestore, saved.SourceReopened, err)
			}
		})
	}
}

func TestExplicitRestoreCollectsEvidenceBeforeRemovingContainers(t *testing.T) {
	service, legacy, _, tx := recoveryTopologyFixture(t)
	tx.TrafficOpened, tx.Strategy = false, managed.StrategyMaintenance
	if err := service.saveTransaction(&tx); err != nil {
		t.Fatal(err)
	}
	control := service.recoveryControl()
	if _, err := control.Initialize(legacy.ID); err != nil {
		t.Fatal(err)
	}
	if err := control.CaptureCheckpoint(legacy.ID, tx.RecoveryPointID, tx.OperationID, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	inspected, removed := false, false
	names := map[string]string{}
	service.Recoveries = &topologyRecoveryStore{point: recovery.Point{ID: tx.RecoveryPointID, Deployment: &legacy}, restore: func() error { return nil }}
	service.Runner = recoveryFixtureRunner(func(_ context.Context, _ io.Reader, out io.Writer, _ string, args ...string) error {
		command := strings.Join(args, " ")
		if _, list, found := strings.Cut(command, "ps --all --quiet"); found {
			for _, name := range strings.Fields(list) {
				sum := sha256.Sum256([]byte(name))
				names[hex.EncodeToString(sum[:])] = name
				_, _ = io.WriteString(out, hex.EncodeToString(sum[:])+"\n")
			}
		}
		if strings.Contains(command, "{{.State.StartedAt}}") {
			inspected = true
			if removed {
				t.Error("containers were inspected after their removal")
			}
			_, _ = io.WriteString(out, stoppedBeforePoint+" "+names[args[len(args)-1]])
		}
		removed = removed || strings.Contains(command, "down --remove-orphans")
		return nil
	})
	if err := service.Rollback(context.Background(), legacy.ID, recovery.RestoreRequest{PointID: tx.RecoveryPointID, TransactionID: "test-restore-transaction"}); err != nil {
		t.Fatal(err)
	}
	saved, err := service.readTransaction(legacy.ID)
	if err != nil || !inspected || !removed || saved.UnchangedRestore != "test-restore-transaction" || saved.Status != update.StatusRolledBack {
		t.Fatalf("inspected=%v removed=%v claim=%q status=%s error=%v", inspected, removed, saved.UnchangedRestore, saved.Status, err)
	}
}

func TestUpdateHoldsItsOwnRestoreAfterAManualStart(t *testing.T) {
	for name, tc := range map[string]struct {
		started string
		missing string
		held    bool
	}{
		"nothing started":         {started: stoppedBeforePoint},
		"containers were removed": {started: stoppedBeforePoint, missing: "all"},
		"started by hand":         {started: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), held: true},
	} {
		t.Run(name, func(t *testing.T) {
			host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
			host.started, host.missing = tc.started, tc.missing
			tx, err := host.service.readTransaction(host.config.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The recorded Docker calls cannot finish a held start, which is not the subject here.
			_ = host.service.restoreBeforeTraffic(context.Background(), &tx)
			record, err := host.service.recoveryControl().Reopening(host.config.ID, host.epoch)
			saved, readErr := host.service.readTransaction(host.config.ID)
			if readErr != nil || saved.SourceReopened != tc.held {
				t.Fatalf("reopened=%v want=%v error=%v", saved.SourceReopened, tc.held, readErr)
			}
			if tc.held && (!errors.Is(err, os.ErrNotExist) || host.phase() == "ready") {
				t.Fatalf("a site that ran was reopened: %+v %v", record, err)
			}
			if !tc.held && (err != nil || host.phase() != "ready") {
				t.Fatalf("the unchanged site stayed %s: %v", host.phase(), err)
			}
		})
	}
}

func TestOnlyTheReopenCommandReleasesAReadOnlySite(t *testing.T) {
	host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
	host.hold()
	// A backup ends with the same resume and must leave the site as it was.
	host.readOnly = true
	_ = host.service.Resume(context.Background(), host.config.ID)
	if host.phase() != "http_ready" {
		t.Fatalf("resuming services changed the phase to %s", host.phase())
	}
	host.readOnly = false
	plan, err := host.service.PreviewReopen(context.Background(), host.config.ID)
	if err != nil || !plan.SourceUnchanged {
		t.Fatalf("plan=%+v error=%v", plan, err)
	}
	host.fail = "--wait-timeout 180"
	if _, err := host.service.Reopen(context.Background(), host.config.ID, plan.PlanSHA256); err == nil || !strings.Contains(err.Error(), "reopen --instance primary --plan-sha256 "+plan.PlanSHA256) {
		t.Fatalf("the error does not say how to continue: %v", err)
	}
	host.fail = ""
	if _, err := host.service.Reopen(context.Background(), host.config.ID, plan.PlanSHA256); err != nil || host.phase() != "ready" {
		t.Fatalf("phase=%s error=%v", host.phase(), err)
	}
}

func TestInterruptedAutomaticReopeningFinishesWithTheSameDecision(t *testing.T) {
	for _, step := range []string{" redis", storageOwnershipCommand, "--phase=inspect", "artisan up", "--wait-timeout 180"} {
		t.Run(step, func(t *testing.T) {
			host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
			host.fail = step
			if err := host.service.Resume(context.Background(), host.config.ID); err == nil {
				t.Fatal("missing simulated interruption")
			}
			host.fail = ""
			restarted := &Service{StateDir: host.service.StateDir, Runner: host, Recoveries: host.service.Recoveries, Doctor: host.service.Doctor}
			host.service = restarted
			if err := restarted.Resume(context.Background(), host.config.ID); err != nil {
				t.Fatal(err)
			}
			if host.phase() != "ready" {
				t.Fatal("retry left the site read-only")
			}
		})
	}
}

func TestReopenReturnsASiteHeldByAnOlderUpdater(t *testing.T) {
	host := newReopenHost(t, "3.1.0", "interrupted-switch", true)
	host.tx.TrafficOpened, host.tx.Stage = true, "resume"
	host.save()
	host.hold()
	plan, err := host.service.PreviewReopen(context.Background(), host.config.ID)
	if err != nil || !plan.SourceUnchanged || plan.QuarantinedQueue != 1 || len(plan.Actions) != 0 || plan.PlanSHA256 != plan.Digest() {
		t.Fatalf("plan=%+v error=%v", plan, err)
	}
	if host.phase() != "http_ready" || host.returned {
		t.Fatal("preview changed the site")
	}
	host.fail = "recovery-redis.php " + host.epoch + " return"
	if _, err := host.service.Reopen(context.Background(), host.config.ID, plan.PlanSHA256); err == nil || host.phase() != "http_ready" {
		t.Fatalf("opened before the queues returned: %v", err)
	}
	host.fail = ""
	if _, err := host.service.Reopen(context.Background(), host.config.ID, plan.PlanSHA256); err != nil {
		t.Fatal(err)
	}
	if !host.returned || host.applied != 0 || host.phase() != "ready" {
		t.Fatalf("returned=%v applied=%d phase=%s", host.returned, host.applied, host.phase())
	}
}

func TestReopenRefusesChangedQueueEvidence(t *testing.T) {
	host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
	host.hold()
	host.queues = "[]"
	if _, err := host.service.PreviewReopen(context.Background(), host.config.ID); err == nil || !strings.Contains(err.Error(), "evidence changed") {
		t.Fatalf("missing queues were accepted: %v", err)
	}
}

func confirmedHost(t *testing.T, version string) *reopenHost {
	host := newReopenHost(t, version, "explicit-restore", true)
	host.tx.TrafficOpened, host.tx.Stage = true, "observe"
	host.save()
	host.hold()
	return host
}

func TestSiteThatRanAfterThePointNeedsTheReviewedPlan(t *testing.T) {
	host := confirmedHost(t, "3.3.1")
	ctx := context.Background()
	plan, err := host.service.PreviewReopen(ctx, host.config.ID)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SourceUnchanged || plan.Version != "3.3.1" || plan.RecoveryPointAt.IsZero() || plan.RestoredAt.IsZero() || len(plan.Actions) != 1 || plan.Actions[0].IDs[1] != 9 || len(plan.Checks) != 1 {
		t.Fatalf("incomplete preview: %+v", plan)
	}
	if again, err := host.service.PreviewReopen(ctx, host.config.ID); err != nil || again.PlanSHA256 != plan.PlanSHA256 {
		t.Fatalf("preview is not stable: %v", err)
	}
	if _, err := host.service.Reopen(ctx, host.config.ID, "short"); err == nil {
		t.Fatal("accepted an invalid digest")
	}
	host.rows = strings.Repeat("8", 64)
	if _, err := host.service.Reopen(ctx, host.config.ID, plan.PlanSHA256); err == nil || !strings.Contains(err.Error(), "changed after preview") || host.applied != 0 {
		t.Fatalf("stale preview was applied: %v", err)
	}
	host.rows = strings.Repeat("7", 64)
	if _, err := host.service.Reopen(ctx, host.config.ID, plan.PlanSHA256); err != nil {
		t.Fatal(err)
	}
	if host.applied != 1 || host.returned || host.phase() != "ready" {
		t.Fatalf("applied=%d returned=%v phase=%s", host.applied, host.returned, host.phase())
	}
	// Repeating the command after success only checks the services again.
	host.commands = nil
	if _, err := host.service.Reopen(ctx, host.config.ID, plan.PlanSHA256); err != nil || host.applied != 1 || host.ran("geoflow-recovery-") != 0 {
		t.Fatalf("repeat changed data: %v %v", err, host.commands)
	}
	if _, err := host.service.Reopen(ctx, host.config.ID, strings.Repeat("9", 64)); !errors.Is(err, update.ErrNotHeld) {
		t.Fatalf("an unrelated plan was accepted on a running site: %v", err)
	}
	if _, err := host.service.PreviewReopen(ctx, host.config.ID); !errors.Is(err, update.ErrNotHeld) {
		t.Fatalf("previewed a running site: %v", err)
	}
}

func TestInterruptedConfirmedReopeningContinuesWithTheRecordedPlan(t *testing.T) {
	for _, step := range []string{"recovery-reopen.php apply", "artisan up", "--wait-timeout 180"} {
		t.Run(step, func(t *testing.T) {
			host := confirmedHost(t, "3.2.1")
			ctx := context.Background()
			plan, err := host.service.PreviewReopen(ctx, host.config.ID)
			if err != nil {
				t.Fatal(err)
			}
			host.fail = step
			if _, err := host.service.Reopen(ctx, host.config.ID, plan.PlanSHA256); err == nil {
				t.Fatal("missing simulated interruption")
			}
			held := step == "recovery-reopen.php apply"
			if (host.phase() == "http_ready") != held {
				t.Fatalf("phase=%s after %s", host.phase(), step)
			}
			host.fail = ""
			if held {
				// A resume by any other operation must not skip the rules.
				if a, _ := host.service.recoveryControl().Read(host.config.ID); true {
					if done, err := host.service.reopenUnchanged(ctx, host.config, a); done || err != nil {
						t.Fatalf("confirmed decision finished without its rules: %v %v", done, err)
					}
				}
				recorded, err := host.service.PreviewReopen(ctx, host.config.ID)
				if err != nil || recorded.PlanSHA256 != plan.PlanSHA256 {
					t.Fatalf("recorded plan was replaced: %v", err)
				}
				if _, err := host.service.Reopen(ctx, host.config.ID, strings.Repeat("9", 64)); err == nil {
					t.Fatal("another plan replaced the recorded decision")
				}
			}
			if _, err := host.service.Reopen(ctx, host.config.ID, plan.PlanSHA256); err != nil || host.phase() != "ready" {
				t.Fatalf("retry: phase=%s error=%v", host.phase(), err)
			}
		})
	}
}

func TestUnreviewedVersionStaysReadOnly(t *testing.T) {
	for _, version := range []string{"3.1.0", "3.2.0", "3.4.0"} {
		host := confirmedHost(t, version)
		if _, err := host.service.PreviewReopen(context.Background(), host.config.ID); err == nil || !strings.Contains(err.Error(), "not available for GEOFlow "+version) {
			t.Fatalf("%s: %v", version, err)
		}
		if host.phase() != "http_ready" || host.ran("recovery-reopen.php") != 0 {
			t.Fatalf("%s reached the database rules", version)
		}
	}
}

func TestReopenedEvidenceMatchesTheStoredManifest(t *testing.T) {
	host := newReopenHost(t, "3.3.1", "interrupted-switch", true)
	host.hold()
	stored, err := os.ReadFile(filepath.Join(host.evidence(), "queues.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(stored)
	a, err := host.service.recoveryControl().Read(host.config.ID)
	if err != nil || a.RedisManifestSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest digest differs: %v", err)
	}
}
