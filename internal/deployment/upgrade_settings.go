package deployment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
	"gopkg.in/yaml.v3"
)

var replicaVariablePattern = regexp.MustCompile(`^\$\{([A-Z][A-Z0-9_]*):-[0-9]+\}$`)

// checkUpgradeSettings rejects site settings that are certain to fail the release
// later, after the site has stopped or after traffic has moved. Reporting them in
// the preview lets the administrator correct them while the site is still open.
func checkUpgradeSettings(config instance.Config, release managed.Release) error {
	if len(release.UpgradePlan) == 0 {
		return nil
	}
	plan, err := release.Plan()
	if err != nil {
		return err
	}
	environment, err := os.ReadFile(filepath.Join(config.Root, ".env.prod"))
	if err != nil {
		return err
	}
	for _, step := range plan.Steps {
		if step.Kind != "security_audit" {
			continue
		}
		if strings.Trim(siteSetting(environment, "GEOFLOW_OUTBOUND_PRIVATE_TARGETS"), ", \t") != "" {
			return errors.New("GEOFLOW_OUTBOUND_PRIVATE_TARGETS is set and the signed security audit rejects private outbound exceptions; review them, clear the value for this upgrade, preview again, and restore the reviewed value afterwards")
		}
		switch strings.ToLower(siteSetting(environment, "GEOFLOW_LEGACY_IMAGE_PATH_INPUT")) {
		case "1", "true", "on", "yes":
			return errors.New("GEOFLOW_LEGACY_IMAGE_PATH_INPUT is enabled and the signed security audit rejects it; set it to false and preview again")
		}
		break
	}
	return checkReplicas(release.ComposeTemplate, environment)
}

// siteSetting reads an optional value the way Compose does: the last assignment
// wins and an unquoted trailing comment is not part of the value.
func siteSetting(environment []byte, key string) string {
	value := ""
	for _, line := range strings.Split(string(environment), "\n") {
		name, raw, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.TrimSpace(strings.TrimPrefix(name, "export ")) != key {
			continue
		}
		raw = strings.TrimSpace(raw)
		if quote := strings.IndexAny(raw, "\"'"); quote == 0 {
			raw, _, _ = strings.Cut(raw[1:], raw[:1])
		} else if strings.HasPrefix(raw, "#") {
			raw = ""
		} else {
			raw, _, _ = strings.Cut(raw, " #")
		}
		value = strings.TrimSpace(raw)
	}
	return value
}

// Every declared service must be running before a release is accepted, so a zero
// replica count would fail only after the new release has taken traffic.
func checkReplicas(template, environment []byte) error {
	var document struct {
		Services map[string]struct {
			Deploy struct {
				Replicas string `yaml:"replicas"`
			} `yaml:"deploy"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(template, &document); err != nil {
		return err
	}
	for name, service := range document.Services {
		match := replicaVariablePattern.FindStringSubmatch(service.Deploy.Replicas)
		if match == nil {
			continue
		}
		value := siteSetting(environment, match[1])
		if value == "" {
			continue
		}
		if count, err := strconv.Atoi(value); err != nil || count < 1 {
			return fmt.Errorf("%s must be a positive number because %s needs at least one container", match[1], name)
		}
	}
	return nil
}
