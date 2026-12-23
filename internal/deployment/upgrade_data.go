package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
)

var findingCodePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)

// These findings describe container settings. The running containers may still
// carry a value that .env.prod no longer has, so checkUpgradeSettings reads the
// file instead.
var settingFindings = map[string]bool{
	"OUTBOUND_PRIVATE_TARGETS_CONFIGURED": true,
	"LEGACY_IMAGE_PATH_INPUT_ENABLED":     true,
	"MANAGED_IMAGE_DELETION_NOT_READY":    true,
}

type siteDataReport struct {
	Status string `json:"status"`
	Counts struct {
		TasksDeferred int `json:"tasks_deferred"`
	} `json:"counts"`
	Findings []struct {
		Code  string `json:"code"`
		Count int    `json:"count"`
	} `json:"findings"`
}

var siteDataChecks = map[string]struct {
	arguments []string
	problem   func(siteDataReport) string
}{
	"retrieval_backfill": {
		[]string{"geoflow:backfill-ai-quality-retrieval", "--verify", "--json"},
		func(report siteDataReport) string {
			// The upgrade fills every other count itself.
			if report.Counts.TasksDeferred == 0 {
				return ""
			}
			return fmt.Sprintf("%d tasks have no AI quality retrieval mode and no usable knowledge base chunks; run php artisan geoflow:backfill-ai-quality-retrieval in the app container, then repair the knowledge base chunks of the tasks that remain deferred", report.Counts.TasksDeferred)
		},
	},
	"managed_images": {
		[]string{"geoflow:managed-images:readiness", "--dry-run", "--json"},
		func(report siteDataReport) string {
			if report.Status != "fail" {
				return ""
			}
			return "managed image records are incomplete; run php artisan geoflow:managed-images:readiness in the app container and resolve the images it still reports"
		},
	},
	"security_audit": {
		[]string{"geoflow:security-audit", "--json"},
		func(report siteDataReport) string {
			codes := []string{}
			for _, finding := range report.Findings {
				if !settingFindings[finding.Code] && findingCodePattern.MatchString(finding.Code) {
					codes = append(codes, fmt.Sprintf("%s (%d)", finding.Code, finding.Count))
				}
			}
			if len(codes) == 0 {
				return ""
			}
			sort.Strings(codes)
			return "the security audit reports " + strings.Join(codes, ", ") + "; run php artisan geoflow:security-audit in the app container and follow its remediation"
		},
	},
}

// checkSiteData runs the read-only form of the signed upgrade's data steps on the
// open site. Once the recovery point exists, a failing step restores the data but
// leaves the site read-only with background work held, so these problems must
// surface before anything stops.
func (service *Service) checkSiteData(ctx context.Context, config instance.Config, release managed.Release) error {
	if len(release.UpgradePlan) == 0 {
		return nil
	}
	plan, err := release.Plan()
	if err != nil {
		return err
	}
	problems := []string{}
	for _, step := range plan.Steps {
		check, ok := siteDataChecks[step.Kind]
		if !ok {
			continue
		}
		arguments := append(composeArguments(config.Root, config.EnvironmentFile, config.ComposeFile),
			"exec", "-T", "--user", "33:33", "app", "php", "artisan")
		arguments = append(append(arguments, check.arguments...), "--no-interaction")
		var output boundedOutput
		runErr := service.runner().Run(ctx, nil, &output, "docker", arguments...)
		if err := ctx.Err(); err != nil {
			return err
		}
		var report siteDataReport
		if runErr == nil || output.exceeded || json.Unmarshal(output.Bytes(), &report) != nil {
			// Older source releases do not have every check. The upgrade itself
			// still runs the signed step, as it did before this preview check.
			continue
		}
		if problem := check.problem(report); problem != "" {
			problems = append(problems, problem)
		}
	}
	if len(problems) > 0 {
		return errors.New("the site data would stop this upgrade: " + strings.Join(problems, "; ") + "; then preview again")
	}
	return nil
}
