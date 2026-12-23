package deployment

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
)

func auditedRelease(t *testing.T) managed.Release {
	t.Helper()
	release := testRelease(t, false)
	plan, err := release.Plan()
	if err != nil {
		t.Fatal(err)
	}
	plan.Steps = append(plan.Steps, managed.UpgradeStep{ID: "security_audit", Kind: "security_audit", Phase: "apply", TimeoutSeconds: 30})
	release.UpgradePlan, err = json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func TestUpgradeSettingsAreRejectedBeforeTheSiteStops(t *testing.T) {
	audited, plain := auditedRelease(t), testRelease(t, false)
	legacy := audited
	legacy.UpgradePlan = nil
	for _, test := range []struct {
		name, environment, want string
		release                 managed.Release
	}{
		{"defaults", "", "", audited},
		{"private target", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=llm.internal:8080\n", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS", audited},
		{"quoted private target", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=\"llm.internal:8080\" # model\n", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS", audited},
		{"cleared", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=\n", "", audited},
		{"cleared with quotes", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=\"\"\n", "", audited},
		{"cleared with comment", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS= # llm.internal:8080\n", "", audited},
		{"commented out", "# GEOFLOW_OUTBOUND_PRIVATE_TARGETS=llm.internal:8080\n", "", audited},
		{"last assignment wins", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=llm.internal:8080\nGEOFLOW_OUTBOUND_PRIVATE_TARGETS=\n", "", audited},
		{"legacy image input", "GEOFLOW_LEGACY_IMAGE_PATH_INPUT=true\n", "GEOFLOW_LEGACY_IMAGE_PATH_INPUT", audited},
		{"legacy image input off", "GEOFLOW_LEGACY_IMAGE_PATH_INPUT=false\n", "", audited},
		{"release without the audit", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=llm.internal:8080\n", "", plain},
		{"release without a plan", "GEOFLOW_OUTBOUND_PRIVATE_TARGETS=llm.internal:8080\n", "", legacy},
		{"no generation workers", "GEOFLOW_TASK_GENERATION_CONCURRENCY=0\n", "GEOFLOW_TASK_GENERATION_CONCURRENCY", plain},
		{"no inspection workers", "AI_QUALITY_QUEUE_REPLICAS=0\n", "AI_QUALITY_QUEUE_REPLICAS", plain},
		{"malformed replicas", "GEOFLOW_TASK_GENERATION_CONCURRENCY=two\n", "GEOFLOW_TASK_GENERATION_CONCURRENCY", plain},
		{"more workers", "GEOFLOW_TASK_GENERATION_CONCURRENCY=4 # busy site\n", "", plain},
		{"empty uses the default", "GEOFLOW_TASK_GENERATION_CONCURRENCY=\n", "", plain},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := canonicalTemp(t)
			writeTest(t, filepath.Join(root, ".env.prod"), []byte("APP_URL=https://site.test\n"+test.environment))
			err := checkUpgradeSettings(instance.Config{ID: "primary", Root: root}, test.release)
			if test.want == "" {
				if err != nil {
					t.Fatalf("rejected a valid site: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one naming %s", err, test.want)
			}
			if strings.Contains(err.Error(), "llm.internal") {
				t.Fatalf("error exposes the configured address: %v", err)
			}
		})
	}
}
