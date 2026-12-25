package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// ErrNotHeld reports that no completed restore is keeping the site read-only.
var ErrNotHeld = errors.New("the site is not held after a restore; there is nothing to reopen")

type ReopenItems struct {
	Name string  `json:"name"`
	IDs  []int64 `json:"ids"`
}

// ReopenPlan is what a host administrator reviews before a restored site
// accepts writes and background work again.
type ReopenPlan struct {
	SchemaVersion    int       `json:"schema_version"`
	InstanceID       string    `json:"instance_id"`
	Epoch            string    `json:"epoch"`
	RecoveryPointID  string    `json:"recovery_point_id"`
	RecoveryPointAt  time.Time `json:"recovery_point_at"`
	RestoredAt       time.Time `json:"restored_at"`
	Version          string    `json:"version"`
	SourceUnchanged  bool      `json:"source_unchanged"`
	QuarantinedQueue int       `json:"quarantined_queues"`
	// Actions lists the records that change; Checks lists records that stay as
	// they are but may already have been completed outside the site.
	Actions    []ReopenItems `json:"actions"`
	Checks     []ReopenItems `json:"checks"`
	RowsSHA256 string        `json:"rows_sha256,omitempty"`
	PlanSHA256 string        `json:"plan_sha256"`
}

// Digest covers every reviewed field except the digest itself.
func (plan ReopenPlan) Digest() string {
	plan.PlanSHA256 = ""
	data, err := json.Marshal(plan)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
