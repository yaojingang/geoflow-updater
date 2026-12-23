package recoverycontrol

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ReopenReason states why a restored generation may accept writes again.
type ReopenReason string

const (
	// SourceUnchanged means traffic never opened after the recovery point, so
	// the restored data is exactly what the stopped site held.
	SourceUnchanged ReopenReason = "source_unchanged"
	// Confirmed means a host administrator approved holding every pending
	// intent that could repeat work done after the recovery point.
	Confirmed ReopenReason = "confirmed"
)

// Reopening is committed before anything returns to service. It stays on disk
// as evidence and lets an interrupted attempt finish with the same decision.
type Reopening struct {
	SchemaVersion int             `json:"schema_version"`
	Epoch         string          `json:"epoch"`
	NextEpoch     string          `json:"next_epoch"`
	TransactionID string          `json:"transaction_id"`
	PointID       string          `json:"point_id"`
	Reason        ReopenReason    `json:"reason"`
	PlanSHA256    string          `json:"plan_sha256,omitempty"`
	Plan          json.RawMessage `json:"plan,omitempty"`
	RecordedAt    time.Time       `json:"recorded_at"`
}

const maximumReopening = 4 * 1024 * 1024

func (s Store) reopenings(instance string) string {
	return filepath.Join(s.StateDir, "recovery-control", instance, "reopenings")
}

// RecordReopening binds the decision to the restored generation. A repeated
// call keeps the first record; a different decision for it is refused.
func (s Store) RecordReopening(instance, epoch string, reason ReopenReason, planSHA256 string, plan json.RawMessage) (Reopening, error) {
	var record Reopening
	reviewed := hex64.MatchString(planSHA256) && len(plan) > 0
	if (reason != Confirmed && reason != SourceUnchanged) || (reason == Confirmed && !reviewed) || (!reviewed && (planSHA256 != "" || len(plan) > 0)) {
		return record, errors.New("invalid reopening decision")
	}
	_, err := s.change(instance, false, func(a *Authority) error {
		if a.State.Epoch != epoch || a.State.TransactionID == nil || !a.DataRestored {
			return errors.New("reopening requires the current restored generation")
		}
		existing, err := s.Reopening(instance, epoch)
		if err == nil {
			if existing.Reason != reason || (reason == Confirmed && existing.PlanSHA256 != planSHA256) || existing.TransactionID != *a.State.TransactionID {
				return errors.New("another reopening decision is already recorded")
			}
			record = existing
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		next, err := randomID()
		if err != nil {
			return err
		}
		record = Reopening{SchemaVersion: 1, Epoch: epoch, NextEpoch: next, TransactionID: *a.State.TransactionID,
			PointID: a.PointID, Reason: reason, PlanSHA256: planSHA256, Plan: plan, RecordedAt: time.Now().UTC()}
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if len(data) > maximumReopening {
			return errors.New("reopening plan is too large")
		}
		if err := directory(s.reopenings(instance), 0700); err != nil {
			return err
		}
		return atomic(filepath.Join(s.reopenings(instance), epoch+".json"), append(data, '\n'), 0600)
	})
	return record, err
}

// Reopening reads the decision recorded for a restored generation.
func (s Store) Reopening(instance, epoch string) (Reopening, error) {
	var record Reopening
	if instance != "primary" || !hex32.MatchString(epoch) {
		return record, errors.New("invalid reopening identity")
	}
	path := filepath.Join(s.reopenings(instance), epoch+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return record, err
	}
	if !info.Mode().IsRegular() || info.Size() > maximumReopening+1 || info.Mode().Perm()&0077 != 0 {
		return record, errors.New("unsafe reopening record")
	}
	file, err := os.Open(path)
	if err != nil {
		return record, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maximumReopening+2))
	if err != nil {
		return record, err
	}
	if json.Unmarshal(data, &record) != nil || record.SchemaVersion != 1 || record.Epoch != epoch || !hex32.MatchString(record.NextEpoch) ||
		!identifier.MatchString(record.TransactionID) || !pointID.MatchString(record.PointID) ||
		(record.Reason != SourceUnchanged && record.Reason != Confirmed) || (record.Reason == Confirmed && !hex64.MatchString(record.PlanSHA256)) {
		return record, errors.New("invalid reopening record")
	}
	return record, nil
}

// ReopenedInto finds the decision that produced the current ready generation.
func (s Store) ReopenedInto(instance, epoch string) (Reopening, error) {
	return s.findReopening(instance, func(record Reopening) bool { return record.NextEpoch == epoch })
}

// PointReopened reports whether a restore of this point already returned to
// service. What the site did afterwards is missing from the point.
func (s Store) PointReopened(instance, point string) (bool, error) {
	_, err := s.findReopening(instance, func(record Reopening) bool { return record.PointID == point })
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s Store) findReopening(instance string, matches func(Reopening) bool) (Reopening, error) {
	entries, err := os.ReadDir(s.reopenings(instance))
	if err != nil {
		return Reopening{}, err
	}
	for _, entry := range entries {
		epoch, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || !hex32.MatchString(epoch) {
			continue
		}
		record, err := s.Reopening(instance, epoch)
		if err != nil {
			return Reopening{}, err
		}
		if matches(record) {
			return record, nil
		}
	}
	return Reopening{}, os.ErrNotExist
}

// Reopen is the only transition from a restored generation back to ready. The
// recorded generation replaces the restored one, so credentials and requests
// bound to the restored generation stay invalid.
func (s Store) Reopen(instance, epoch string) (Authority, error) {
	return s.change(instance, false, func(a *Authority) error {
		record, err := s.Reopening(instance, epoch)
		if err != nil {
			return err
		}
		if a.State.Phase == "ready" && a.State.Epoch == record.NextEpoch {
			return nil
		}
		if a.State.Epoch != epoch || a.State.TransactionID == nil || *a.State.TransactionID != record.TransactionID || a.PointID != record.PointID || !a.DataRestored {
			return errors.New("reopening does not match the restored generation")
		}
		if record.Reason == Confirmed && a.State.Phase != "http_ready" {
			return errors.New("a confirmed reopening requires completed recovery validation")
		}
		state := a.State
		state.Epoch, state.TransactionID, state.Phase = record.NextEpoch, nil, "ready"
		*a = Authority{State: state}
		return nil
	})
}
