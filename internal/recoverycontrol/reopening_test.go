package recoverycontrol_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yaojingang/geoflow-updater/internal/recoverycontrol"
)

func restoredStore(t *testing.T, opened bool) (recoverycontrol.Store, recoverycontrol.Authority) {
	t.Helper()
	s := recoverycontrol.Store{StateDir: t.TempDir()}
	const transaction = "recovery-transaction"
	if _, err := s.Begin("primary", "20260827T123456Z-1234abcd", transaction, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	a, err := s.Restored("primary", transaction)
	if err != nil {
		t.Fatal(err)
	}
	if opened {
		if _, err := s.RecordPreparation("primary", transaction, strings.Repeat("b", 64)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecordRedisManifest("primary", transaction, strings.Repeat("c", 64)); err != nil {
			t.Fatal(err)
		}
		if a, err = s.OpenHTTP("primary", transaction); err != nil {
			t.Fatal(err)
		}
	}
	return s, a
}

func TestReopenRotatesOnceToTheRecordedGeneration(t *testing.T) {
	for _, opened := range []bool{false, true} {
		s, held := restoredStore(t, opened)
		epoch := held.State.Epoch
		if _, err := s.Reopen("primary", epoch); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reopened without a recorded decision: %v", err)
		}
		record, err := s.RecordReopening("primary", epoch, recoverycontrol.SourceUnchanged, "", nil)
		if err != nil || record.NextEpoch == epoch {
			t.Fatalf("record=%+v error=%v", record, err)
		}
		repeated, err := s.RecordReopening("primary", epoch, recoverycontrol.SourceUnchanged, "", nil)
		if err != nil || repeated.NextEpoch != record.NextEpoch {
			t.Fatalf("retry chose another generation: %+v %v", repeated, err)
		}
		if current, _ := s.Read("primary"); current.State.Phase == "ready" {
			t.Fatal("recording the decision already opened the site")
		}
		for attempt := 0; attempt < 2; attempt++ {
			a, err := s.Reopen("primary", epoch)
			if err != nil {
				t.Fatal(err)
			}
			if a.State.Phase != "ready" || a.State.Epoch != record.NextEpoch || a.State.TransactionID != nil || a.PointID != "" || a.DataRestored || a.HTTPOpened || a.AdminDigest != "" || a.PreparationSHA256 != "" || a.RedisManifestSHA256 != "" {
				t.Fatalf("incomplete reopening: %+v", a)
			}
		}
		var public map[string]any
		data, err := os.ReadFile(filepath.Join(s.PublicDir("primary"), "state.json"))
		if err != nil || json.Unmarshal(data, &public) != nil || len(public) != 7 || public["phase"] != "ready" || public["epoch"] != record.NextEpoch || public["transaction_id"] != nil {
			t.Fatalf("Core sees another state: %s %v", data, err)
		}
		found, err := s.ReopenedInto("primary", record.NextEpoch)
		if err != nil || found.Epoch != epoch {
			t.Fatalf("lost reopening evidence: %+v %v", found, err)
		}
		// The next failed update must be able to restore again.
		next, err := s.Begin("primary", "20260827T123456Z-1234abcd", "second-transaction", strings.Repeat("a", 64))
		if err != nil || next.State.Epoch == record.NextEpoch {
			t.Fatalf("second restore: %+v %v", next, err)
		}
		if _, err := s.Reopen("primary", epoch); err == nil {
			t.Fatal("an old decision reopened a later restore")
		}
	}
}

func TestReopeningDecisionIsBoundToTheRestoreAndItsPlan(t *testing.T) {
	plan, digest := json.RawMessage(`{"schema_version":1}`), strings.Repeat("d", 64)
	s, held := restoredStore(t, false)
	epoch := held.State.Epoch
	if _, err := s.RecordReopening("primary", strings.Repeat("e", 32), recoverycontrol.SourceUnchanged, "", nil); err == nil {
		t.Fatal("accepted a decision for another generation")
	}
	for name, attempt := range map[string]func() error{
		"unknown reason": func() error { _, err := s.RecordReopening("primary", epoch, "other", "", nil); return err },
		"confirmed without plan": func() error {
			_, err := s.RecordReopening("primary", epoch, recoverycontrol.Confirmed, "", nil)
			return err
		},
		"digest without plan": func() error {
			_, err := s.RecordReopening("primary", epoch, recoverycontrol.SourceUnchanged, digest, nil)
			return err
		},
	} {
		if attempt() == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	if _, err := s.RecordReopening("primary", epoch, recoverycontrol.Confirmed, digest, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordReopening("primary", epoch, recoverycontrol.Confirmed, strings.Repeat("e", 64), plan); err == nil {
		t.Fatal("a different plan replaced the confirmed one")
	}
	if _, err := s.RecordReopening("primary", epoch, recoverycontrol.SourceUnchanged, "", nil); err == nil {
		t.Fatal("an automatic decision replaced the confirmed one")
	}
	if _, err := s.Reopen("primary", epoch); err == nil {
		t.Fatal("a confirmed decision skipped recovery validation")
	}
	path := filepath.Join(s.StateDir, "recovery-control", "primary", "reopenings", epoch+".json")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("reopening record is not private: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reopening("primary", epoch); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("damaged record was treated as missing: %v", err)
	}
}

func TestReadyOrUnfinishedRestoreCannotBeReopened(t *testing.T) {
	s := recoverycontrol.Store{StateDir: t.TempDir()}
	ready, err := s.Initialize("primary")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordReopening("primary", ready.State.Epoch, recoverycontrol.SourceUnchanged, "", nil); err == nil {
		t.Fatal("recorded a reopening for a running site")
	}
	restoring, err := s.Begin("primary", "20260827T123456Z-1234abcd", "recovery-transaction", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordReopening("primary", restoring.State.Epoch, recoverycontrol.SourceUnchanged, "", nil); err == nil {
		t.Fatal("recorded a reopening before the data was restored")
	}
}
