package deployment

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
	"github.com/yaojingang/geoflow-updater/internal/recovery"
	"github.com/yaojingang/geoflow-updater/internal/recoverycontrol"
	"github.com/yaojingang/geoflow-updater/internal/update"
)

//go:embed recovery-reopen.php
var recoveryReopenScript []byte

// The hold rules in recovery-reopen.php were checked against these releases.
// Review them against Core's schedules and delivery states before adding one.
var reopenVersions = []string{"3.2.1", "3.3.1"}

// sourceUnchanged proves that nothing ran between the recovery point and the
// restore. Missing or unreadable evidence always means that something may have.
func (service *Service) sourceUnchanged(id string, a recoverycontrol.Authority) (bool, error) {
	if a.State.TransactionID == nil || !a.DataRestored {
		return false, nil
	}
	// A recorded decision outlives the journal evidence that supported it.
	if record, err := service.recoveryControl().Reopening(id, a.State.Epoch); err == nil {
		return record.Reason == recoverycontrol.SourceUnchanged, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	tx, err := service.readTransaction(id)
	if err != nil || tx.Strategy != managed.StrategyMaintenance || tx.RecoveryPointID == "" || tx.RecoveryPointID != a.PointID {
		return false, nil
	}
	// Only an updater that records the traffic boundary writes this checkpoint.
	if _, err := service.recoveryControl().Checkpoint(id, tx.RecoveryPointID, tx.OperationID); err != nil {
		return false, nil
	}
	if tx.SourceReopened {
		return false, nil
	}
	// A point that already returned to service was followed by normal operation,
	// even if an older updater dropped that fact from the journal.
	if used, err := service.recoveryControl().PointReopened(id, a.PointID); err != nil || used {
		return false, nil
	}
	// An update restores under its own identity only before opening traffic. An
	// explicit restore needs evidence collected for exactly that restore, which
	// an older updater neither collects nor keeps.
	return *a.State.TransactionID == tx.OperationID || (!tx.TrafficOpened && tx.UnchangedRestore == *a.State.TransactionID), nil
}

// markSourceReopened is separate from TrafficOpened, which decides whether an
// interrupted update may still restore by itself.
func (service *Service) markSourceReopened(id string) error {
	tx, err := service.readTransaction(id)
	if err != nil || tx.TrafficOpened || tx.SourceReopened {
		// Without a readable journal nothing can claim unchanged data.
		return nil
	}
	tx.SourceReopened = true
	if err := service.saveTransaction(&tx); err != nil {
		return fmt.Errorf("persist reopening boundary: %w", err)
	}
	return nil
}

// sourceEvidence is what the application containers show about the time since
// the source was frozen for its recovery point.
type sourceEvidence int

const (
	// sourceUnproven means that containers are gone, so a start may have left no trace.
	sourceUnproven sourceEvidence = iota
	sourceNotStarted
	// sourceStarted also covers containers that cannot be read.
	sourceStarted
)

// inspectSource looks for application containers that someone started outside
// the updater while the stopped site waited for its restore.
func (service *Service) inspectSource(ctx context.Context, tx *releaseTransaction) sourceEvidence {
	if tx.Strategy != managed.StrategyMaintenance || tx.RecoveryPointID == "" {
		return sourceUnproven
	}
	frozen, err := service.recoveryControl().CheckpointTime(tx.Source.ID, tx.RecoveryPointID, tx.OperationID)
	if err != nil {
		return sourceUnproven
	}
	expected, err := applicationServices(tx.Source.ComposeFile)
	if err != nil {
		return sourceStarted
	}
	present, clean := service.stoppedSince(ctx, tx.Source, expected, frozen)
	if !clean {
		return sourceStarted
	}
	if tx.LayoutStarted || tx.Source.Layout == LayoutBlueGreen {
		// The update itself starts only the candidate's request services.
		names, err := backgroundServices(tx.Candidate.ComposeFile)
		if err != nil {
			return sourceStarted
		}
		if _, clean := service.stoppedSince(ctx, tx.Candidate, names, frozen); !clean {
			return sourceStarted
		}
	}
	for _, name := range expected {
		if !present[name] {
			return sourceUnproven
		}
	}
	return sourceNotStarted
}

// stoppedSince reports which services still have a container, and whether none
// of these containers started after the given time.
func (service *Service) stoppedSince(ctx context.Context, config instance.Config, names []string, frozen time.Time) (map[string]bool, bool) {
	present := map[string]bool{}
	if len(names) == 0 {
		return present, true
	}
	ids, err := service.containerIDs(ctx, config, names...)
	if err != nil {
		return present, false
	}
	for _, container := range ids {
		var out boundedOutput
		if err := service.runner().Run(ctx, nil, &out, "docker", "inspect", "--format", `{{.State.StartedAt}} {{index .Config.Labels "com.docker.compose.service"}}`, container); err != nil {
			return present, false
		}
		started, name, _ := strings.Cut(strings.TrimSpace(out.String()), " ")
		at, err := time.Parse(time.RFC3339Nano, started)
		if err != nil || at.After(frozen) {
			return present, false
		}
		present[name] = true
	}
	return present, true
}

// recordRestoreEvidence runs before an explicit restore removes any container.
// The claim names that restore, so it cannot support a later one.
func (service *Service) recordRestoreEvidence(ctx context.Context, tx *releaseTransaction, request recovery.RestoreRequest) error {
	claim, reopened := "", tx.SourceReopened
	if !tx.TrafficOpened && !tx.SourceReopened && tx.RecoveryPointID == request.PointID {
		switch service.inspectSource(ctx, tx) {
		case sourceNotStarted:
			claim = request.TransactionID
		case sourceStarted:
			reopened = true
		}
	}
	if tx.UnchangedRestore == claim && tx.SourceReopened == reopened {
		return nil
	}
	tx.UnchangedRestore, tx.SourceReopened = claim, reopened
	if err := service.saveTransaction(tx); err != nil {
		return fmt.Errorf("persist restore evidence: %w", err)
	}
	return nil
}

// reopenUnchanged returns a site to service when its restored data is exactly
// what the stopped site held. It reports false when a person has to decide.
func (service *Service) reopenUnchanged(ctx context.Context, config instance.Config, a recoverycontrol.Authority) (bool, error) {
	if a.State.Phase == "http_ready" {
		// Someone may already rely on this site being read-only. Only the reopen
		// command, which records its decision first, releases it.
		if _, err := service.recoveryControl().Reopening(config.ID, a.State.Epoch); errors.Is(err, os.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	if unchanged, err := service.sourceUnchanged(config.ID, a); err != nil || !unchanged {
		return false, err
	}
	if err := service.startServices(ctx, infrastructureConfig(config), "postgres", "redis"); err != nil {
		return true, err
	}
	// A recovery point brings back the ownership it was created with.
	if err := service.ownStorage(ctx, config); err != nil {
		return true, err
	}
	if a.PreparationSHA256 == "" {
		report, err := service.recoveryPhase(ctx, config, "inspect", *a.State.TransactionID, "")
		if err != nil {
			return true, err
		}
		if report.AdminDigest != a.AdminDigest {
			return true, errors.New("restored administrators differ from the recovery point")
		}
	} else if a.RedisManifestSHA256 == "" {
		// An older updater stopped while hiding the queues. Finish its evidence
		// first, so every hidden queue is known before any of them returns.
		if err := service.quarantineRedis(ctx, config, a); err != nil {
			return true, err
		}
		var err error
		if a, err = service.recoveryControl().Read(config.ID); err != nil {
			return true, err
		}
	}
	return true, service.commitReopening(ctx, config, a, recoverycontrol.SourceUnchanged, "", nil)
}

// commitReopening orders the durable steps: the decision, the closed journal,
// the queues, and only then the generation that lets the application write.
func (service *Service) commitReopening(ctx context.Context, config instance.Config, a recoverycontrol.Authority, reason recoverycontrol.ReopenReason, digest string, plan json.RawMessage) error {
	control := service.recoveryControl()
	if _, err := control.Reopening(config.ID, a.State.Epoch); errors.Is(err, os.ErrNotExist) {
		if _, err := control.RecordReopening(config.ID, a.State.Epoch, reason, digest, plan); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// From here on the journal no longer proves that the source is unchanged.
	if err := service.markSourceReopened(config.ID); err != nil {
		return err
	}
	if reason == recoverycontrol.SourceUnchanged && a.RedisManifestSHA256 != "" {
		if err := service.returnQueues(ctx, config, a); err != nil {
			return err
		}
	}
	_, err := control.Reopen(config.ID, a.State.Epoch)
	return err
}

func (service *Service) returnQueues(ctx context.Context, config instance.Config, a recoverycontrol.Authority) error {
	if _, err := service.quarantinedQueues(ctx, config, a); err != nil {
		return err
	}
	_, _, err := service.redisProgram(ctx, config, a.State.Epoch, "return")
	return err
}

// quarantinedQueues compares the hidden queues with the evidence kept on the host.
func (service *Service) quarantinedQueues(ctx context.Context, config instance.Config, a recoverycontrol.Authority) (int, error) {
	evidence, count, err := service.redisProgram(ctx, config, a.State.Epoch, "inspect")
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256(evidence)
	if hex.EncodeToString(sum[:]) != a.RedisManifestSHA256 {
		return 0, errors.New("Redis quarantine evidence changed")
	}
	return count, nil
}

func (service *Service) heldSite(id string) (instance.Config, recoverycontrol.Authority, error) {
	config, err := service.loadConfig(id)
	if err != nil {
		return config, recoverycontrol.Authority{}, err
	}
	a, err := service.recoveryControl().Read(id)
	if err != nil {
		return config, a, err
	}
	switch a.State.Phase {
	case "ready":
		return config, a, update.ErrNotHeld
	case "http_ready":
		return config, a, nil
	}
	return config, a, errors.New("the restore is incomplete; finish it before reopening the site")
}

// PreviewReopen lists what a reopening would change and changes nothing.
func (service *Service) PreviewReopen(ctx context.Context, id string) (update.ReopenPlan, error) {
	config, a, err := service.heldSite(id)
	if err != nil {
		return update.ReopenPlan{}, err
	}
	record, err := service.recoveryControl().Reopening(id, a.State.Epoch)
	if err == nil && len(record.Plan) > 0 {
		var plan update.ReopenPlan
		if json.Unmarshal(record.Plan, &plan) != nil || plan.PlanSHA256 != record.PlanSHA256 || plan.Digest() != record.PlanSHA256 {
			return plan, errors.New("the recorded reopening plan is invalid")
		}
		return plan, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return update.ReopenPlan{}, err
	}
	return service.reopenPlan(ctx, config, a)
}

func (service *Service) reopenPlan(ctx context.Context, config instance.Config, a recoverycontrol.Authority) (update.ReopenPlan, error) {
	plan := update.ReopenPlan{SchemaVersion: 1, InstanceID: config.ID, Epoch: a.State.Epoch, RecoveryPointID: a.PointID, Version: config.Version,
		Actions: []update.ReopenItems{}, Checks: []update.ReopenItems{}}
	var err error
	if plan.SourceUnchanged, err = service.sourceUnchanged(config.ID, a); err != nil {
		return plan, err
	}
	points, err := service.ListRecoveryPoints(config.ID)
	if err != nil {
		return plan, err
	}
	for _, point := range points {
		if point.ID == a.PointID {
			plan.RecoveryPointAt = point.CreatedAt.UTC()
		}
	}
	// Written once, right before the restore replaced any data.
	archives, err := os.Stat(filepath.Join(service.recoveryControl().StateDir, "recovery-control", config.ID, "quarantine", a.State.Epoch, "archives.json"))
	if err != nil {
		return plan, err
	}
	plan.RestoredAt = archives.ModTime().UTC()
	if plan.QuarantinedQueue, err = service.quarantinedQueues(ctx, config, a); err != nil {
		return plan, err
	}
	if !plan.SourceUnchanged {
		if !slices.Contains(reopenVersions, config.Version) {
			return plan, fmt.Errorf("reopening after a restore is not available for GEOFlow %s; the site stays read-only", config.Version)
		}
		report, err := service.reopenProgram(ctx, config, a, "inspect", "")
		if err != nil {
			return plan, err
		}
		plan.Actions, plan.Checks, plan.RowsSHA256 = report.Actions, report.Checks, report.RowsSHA256
	}
	plan.PlanSHA256 = plan.Digest()
	return plan, nil
}

// Reopen applies a reviewed plan. Repeating the same call finishes an attempt
// that stopped at any point, including after the site became writable.
func (service *Service) Reopen(ctx context.Context, id, digest string) (update.ReopenPlan, error) {
	if !recoveryDigest.MatchString(digest) {
		return update.ReopenPlan{}, errors.New("a reviewed reopening plan is required")
	}
	control := service.recoveryControl()
	config, a, err := service.heldSite(id)
	if errors.Is(err, update.ErrNotHeld) {
		record, readErr := control.ReopenedInto(id, a.State.Epoch)
		if errors.Is(readErr, os.ErrNotExist) || (readErr == nil && record.PlanSHA256 != digest) {
			return update.ReopenPlan{}, err
		}
		if readErr != nil {
			return update.ReopenPlan{}, readErr
		}
		var plan update.ReopenPlan
		if json.Unmarshal(record.Plan, &plan) != nil {
			return plan, errors.New("the recorded reopening plan is invalid")
		}
		return plan, service.resumeReopened(ctx, id, digest)
	}
	if err != nil {
		return update.ReopenPlan{}, err
	}
	// A recorded decision is reused, because its rows may already be held.
	plan, err := service.PreviewReopen(ctx, id)
	if err != nil {
		return plan, err
	}
	if plan.PlanSHA256 != digest {
		return plan, errors.New("the reopening plan changed after preview; review it again")
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return plan, err
	}
	reason := recoverycontrol.SourceUnchanged
	if !plan.SourceUnchanged {
		reason = recoverycontrol.Confirmed
	}
	if _, err := control.RecordReopening(id, a.State.Epoch, reason, digest, encoded); err != nil {
		return plan, err
	}
	if reason == recoverycontrol.Confirmed {
		if _, err := service.reopenProgram(ctx, config, a, "apply", plan.RowsSHA256); err != nil {
			return plan, fmt.Errorf("nothing was reopened; repeat the same command, or restore recovery point %s again and review a new plan: %w", a.PointID, err)
		}
	}
	if err := service.commitReopening(ctx, config, a, reason, digest, encoded); err != nil {
		return plan, err
	}
	return plan, service.resumeReopened(ctx, id, digest)
}

func (service *Service) resumeReopened(ctx context.Context, id, digest string) error {
	err := service.Resume(ctx, id)
	if err == nil {
		err = service.Verify(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("the site is open but its services are not running; repeat geoflow-updater reopen --instance %s --plan-sha256 %s: %w", id, digest, err)
	}
	return nil
}

type reopenReport struct {
	SchemaVersion int                  `json:"schema_version"`
	Status        string               `json:"status"`
	Epoch         string               `json:"epoch"`
	Actions       []update.ReopenItems `json:"actions"`
	Checks        []update.ReopenItems `json:"checks"`
	RowsSHA256    string               `json:"rows_sha256"`
}

func (service *Service) reopenProgram(ctx context.Context, config instance.Config, a recoverycontrol.Authority, mode, rows string) (reopenReport, error) {
	var report reopenReport
	args := []string{mode, a.State.Epoch, *a.State.TransactionID}
	if mode == "apply" {
		args = append(args, rows)
	}
	out, err := service.fixedProgram(ctx, config, "recovery-reopen.php", recoveryReopenScript, args...)
	if err != nil {
		return report, fmt.Errorf("reopening %s failed: %w", mode, err)
	}
	if json.Unmarshal(out, &report) != nil || report.SchemaVersion != 1 || report.Status != "pass" || report.Epoch != a.State.Epoch ||
		report.Actions == nil || report.Checks == nil || !recoveryDigest.MatchString(report.RowsSHA256) {
		return report, errors.New("invalid reopening evidence")
	}
	return report, nil
}

// fixedProgram runs one embedded script in an isolated container of the
// restored release, without its entrypoint, migrations, or dependencies.
func (service *Service) fixedProgram(ctx context.Context, config instance.Config, name string, script []byte, args ...string) ([]byte, error) {
	dir := filepath.Join(service.recoveryControl().StateDir, "recovery-control", config.ID, "scripts")
	if err := safeDirectory(dir, 0755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	if err := replaceContents(path, script, 0444); err != nil {
		return nil, err
	}
	arguments, err := service.runtimeArguments(config)
	if err != nil {
		return nil, err
	}
	target := "/run/geoflow-" + name
	arguments = append(arguments, "run", "--rm", "--no-deps", "--user", "33:33", "--entrypoint", "php", "-v", path+":"+target+":ro", "init", target)
	var out boundedOutput
	if err := service.runner().Run(ctx, nil, &out, "docker", append(arguments, args...)...); err != nil {
		return nil, err
	}
	if out.exceeded {
		return nil, errors.New("fixed program output exceeded limit")
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// redisProgram returns the canonical evidence of the hidden queues.
func (service *Service) redisProgram(ctx context.Context, config instance.Config, epoch, mode string) ([]byte, int, error) {
	out, err := service.fixedProgram(ctx, config, "recovery-redis.php", recoveryRedisScript, epoch, mode)
	if err != nil {
		return nil, 0, fmt.Errorf("Redis %s failed: %w", mode, err)
	}
	var report struct {
		SchemaVersion int               `json:"schema_version"`
		Status        string            `json:"status"`
		Epoch         string            `json:"epoch"`
		Entries       []json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(out, &report) != nil || report.SchemaVersion != 1 || report.Status != "pass" || report.Epoch != epoch || report.Entries == nil {
		return nil, 0, errors.New("invalid Redis quarantine evidence")
	}
	canonical, err := json.Marshal(report)
	return canonical, len(report.Entries), err
}
