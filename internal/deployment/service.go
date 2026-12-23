package deployment

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/doctor"
	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
	"github.com/yaojingang/geoflow-updater/internal/recovery"
	"gopkg.in/yaml.v3"
)

var (
	instanceIDPattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	recoveryIDPattern     = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[a-f0-9]{8}$`)
	composeServicePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

type ReleaseResolver interface {
	Current(context.Context) (managed.Release, error)
}

type Diagnostician interface {
	Run(context.Context, string) doctor.Report
}

type CommandRunner interface {
	Run(context.Context, io.Reader, io.Writer, string, ...string) error
}

type RecoveryStore interface {
	Create(context.Context, instance.Config, string, recovery.Database) (recovery.Point, error)
	Validate(instance.Config, string) error
	Restore(context.Context, instance.Config, recovery.RestoreRequest, recovery.Database) error
	List(string) ([]recovery.Point, error)
}

type Service struct {
	Provisioner         freshProvisioner
	ObservationDuration time.Duration
	Chown               func(string, int, int) error
	StateDir            string
	Releases            ReleaseResolver
	Doctor              Diagnostician
	Runner              CommandRunner
	Recoveries          RecoveryStore
	candidateMu         sync.Mutex
}

func (service *Service) Resolve(ctx context.Context, instanceID string) (managed.Release, error) {
	if service.Releases == nil {
		return managed.Release{}, errors.New("trusted release resolver is unavailable")
	}
	release, err := service.Releases.Current(ctx)
	if err != nil {
		return managed.Release{}, fmt.Errorf("resolve signed release: %w", err)
	}
	if err := release.Validate(); err != nil {
		return managed.Release{}, fmt.Errorf("validate signed release: %w", err)
	}
	return release, nil
}

func (service *Service) Preflight(ctx context.Context, instanceID string, release managed.Release) error {
	if err := service.requireRecoveryReady(instanceID); err != nil {
		return err
	}
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}
	if release.Sequence < config.ReleaseSequence {
		return fmt.Errorf("signed release sequence %d does not exceed installed sequence %d", release.Sequence, config.ReleaseSequence)
	}
	if release.Sequence == config.ReleaseSequence {
		if err := service.validateEnrolledConversion(config, release); err != nil {
			return fmt.Errorf("same-release layout conversion is unavailable: %w", err)
		}
	}
	if len(release.VersionDocument) == 0 {
		return errors.New("signed release is missing its version document")
	}
	if _, _, err := release.InfrastructureImages(config.PostgresMajor, config.RedisMajor); err != nil {
		return err
	}
	if service.Doctor == nil {
		return errors.New("deployment diagnostics are unavailable")
	}
	report := service.Doctor.Run(ctx, instanceID)
	if !updatePreflightReportAllowed(report) {
		return fmt.Errorf("current deployment diagnostics returned %s", report.Status)
	}
	if err := checkUpgradeSettings(config, release); err != nil {
		return err
	}
	return service.checkSiteData(ctx, config, release)
}

func (service *Service) validateEnrolledConversion(config instance.Config, release managed.Release) error {
	directory := service.instanceDirectory(config.ID)
	if config.Layout != "" || config.ActiveSlot != "" || config.InfraComposeFile != "" || config.InfraEnvironmentFile != "" ||
		config.ComposeFile != filepath.Join(directory, "docker-compose.managed.yml") || config.EnvironmentFile != filepath.Join(directory, "release.env") {
		return errors.New("only the enrolled legacy layout can be converted")
	}
	if err := release.Validate(); err != nil {
		return err
	}
	plan, err := release.Plan()
	if err != nil || plan.Strategy != managed.StrategyMaintenance || !plan.AllowsSource(config.ReleaseSequence) {
		return errors.New("the enrolled release requires a signed maintenance plan permitting its source")
	}
	if config.Version != release.Version || !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(release.SourceCommit) {
		return errors.New("the enrolled release version or source identity does not match")
	}
	identity, err := json.Marshal(release)
	if err != nil || config.EnrolledReleaseSHA256 != fmt.Sprintf("%x", sha256.Sum256(identity)) {
		return errors.New("the current signed release differs from the complete enrolled release identity")
	}
	for path, expected := range map[string][]byte{
		config.ComposeFile:                         release.ComposeTemplate,
		filepath.Join(config.Root, "version.json"): release.VersionDocument,
	} {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
			return errors.New("the installed deployment content differs from its signed release")
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(actual, expected) {
			return errors.New("the installed deployment content differs from its signed release")
		}
	}
	if info, err := os.Lstat(config.EnvironmentFile); err != nil || !info.Mode().IsRegular() || info.Size() > 1024*1024 {
		return errors.New("the installed release environment is not a bounded regular file")
	}
	environment, err := os.ReadFile(config.EnvironmentFile)
	if err != nil {
		return err
	}
	postgres, redis, err := release.InfrastructureImages(config.PostgresMajor, config.RedisMajor)
	if err != nil {
		return err
	}
	expected, err := replaceEnvironmentValues(environment, map[string]string{
		"GEOFLOW_RELEASE_SEQUENCE": strconv.FormatUint(release.Sequence, 10), "GEOFLOW_VERSION": release.Version,
		"GEOFLOW_APP_IMAGE": release.AppImage, "GEOFLOW_WEB_IMAGE": release.WebImage,
		"GEOFLOW_POSTGRES_IMAGE": postgres, "GEOFLOW_REDIS_IMAGE": redis,
	})
	if err != nil || !bytes.Equal(environment, expected) {
		return errors.New("the installed image pins differ from its signed release")
	}
	return nil
}

func updatePreflightReportAllowed(report doctor.Report) bool {
	if report.Status == doctor.StatusPass {
		return true
	}
	if report.Status != doctor.StatusFail {
		return false
	}
	tolerated := false
	for _, check := range report.Checks {
		switch check.Status {
		case doctor.StatusPass:
			continue
		case doctor.StatusFail:
			if tolerated || check.ID != doctor.RetiredUpdateWorkerCheckID {
				return false
			}
			tolerated = true
		default:
			return false
		}
	}

	return tolerated
}

func (service *Service) Pull(ctx context.Context, instanceID string, release managed.Release) error {
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}
	composePath, environmentPath, err := service.writeCandidate(config, release)
	if err != nil {
		return err
	}
	candidate := config
	candidate.ComposeFile, candidate.EnvironmentFile = composePath, environmentPath
	arguments, err := service.runtimeArguments(candidate)
	if err != nil {
		return err
	}
	arguments = append(arguments, "pull")
	return service.runner().Run(ctx, nil, io.Discard, "docker", arguments...)
}

func (service *Service) Quiesce(ctx context.Context, instanceID string) error {
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}

	return service.quiesce(ctx, instanceID, config)
}

func (service *Service) QuiesceForRecovery(ctx context.Context, instanceID string, recoveryPointID string) error {
	if !recoveryIDPattern.MatchString(recoveryPointID) {
		return errors.New("recovery point identifier is invalid")
	}
	config, err := service.loadConfigForRecovery(instanceID, recoveryPointID)
	if err != nil {
		return err
	}

	topologies, err := service.recoveryTopologies(config)
	if err != nil {
		return err
	}
	return service.quiesce(ctx, instanceID, config, topologies[1:]...)
}

func (service *Service) quiesce(ctx context.Context, instanceID string, config instance.Config, additional ...instance.Config) error {
	drainCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	// A stopped application is a normal state during recovery. Enter maintenance
	// through the fixed one-off image without starting persistent writers.
	if info, err := os.Lstat(filepath.Join(config.Root, "storage")); err == nil && info.IsDir() {
		if err := service.command(drainCtx, config, "run", "--rm", "--no-deps", "--entrypoint", "php", "-e", "AUTO_MIGRATE=false", "-e", "AUTO_INSTALL_ONCE=false", "init", "artisan", "down", "--retry=60"); err != nil {
			return fmt.Errorf("enter maintenance: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("maintenance storage is unavailable")
	}

	// Operation owners persist their resume boundary before recovering services.
	if err := service.drainRetiredWorker(drainCtx); err != nil {
		return err
	}
	if tx, err := service.readTransaction(instanceID); err == nil {
		if err := service.waitUpgradeContainers(drainCtx, tx.OperationID); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	configs := append([]instance.Config{config}, additional...)
	for _, topology := range append([]instance.Config(nil), configs...) {
		if topology.Layout != LayoutBlueGreen {
			continue
		}
		other := topology
		other.ActiveSlot = otherSlot(topology.ActiveSlot)
		other.ComposeFile = filepath.Join(service.instanceDirectory(instanceID), "slots", other.ActiveSlot, "docker-compose.yml")
		other.EnvironmentFile = filepath.Join(filepath.Dir(other.ComposeFile), "release.env")
		if err := regularFile(other.ComposeFile); err == nil {
			if err := regularFile(other.EnvironmentFile); err != nil {
				return err
			}
			configs = append(configs, other)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	seen := map[string]bool{}
	for _, slot := range configs {
		if seen[slot.ComposeFile] {
			continue
		}
		seen[slot.ComposeFile] = true
		if err := service.drainBackground(drainCtx, slot); err != nil {
			return err
		}
		if err := service.drainRequestServices(drainCtx, slot, "reverb", "web", "app"); err != nil {
			return err
		}
	}

	// Redis is stopped gracefully before its files enter a maintenance checkpoint.
	seen = map[string]bool{}
	for _, topology := range configs {
		infra := infrastructureConfig(topology)
		if seen[infra.ComposeFile] {
			continue
		}
		seen[infra.ComposeFile] = true
		if err := service.drainServices(drainCtx, infra, "redis"); err != nil {
			return err
		}
	}
	return nil
}

func (service *Service) CreateRecoveryPoint(ctx context.Context, instanceID string, reason string) (string, error) {
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return "", err
	}
	if service.Recoveries == nil {
		return "", errors.New("recovery point store is unavailable")
	}
	point, err := service.Recoveries.Create(ctx, config, reason, postgresDatabase{config: config, runner: service.runner()})
	if err != nil {
		return "", err
	}
	return point.ID, nil
}

func (service *Service) Migrate(ctx context.Context, instanceID string, _ managed.Release) error {
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}
	composePath, environmentPath := service.candidatePaths(config)
	candidate := config
	candidate.ComposeFile, candidate.EnvironmentFile = composePath, environmentPath
	arguments, err := service.runtimeArguments(candidate)
	if err != nil {
		return err
	}
	arguments = append(arguments, "run", "--rm", "--no-deps", "init", "php", "artisan", "migrate", "--force")
	if err := service.runner().Run(ctx, nil, io.Discard, "docker", arguments...); err != nil {
		return fmt.Errorf("run database migrations: %w", err)
	}
	return nil
}

func (service *Service) Activate(_ context.Context, instanceID string, release managed.Release) error {
	service.candidateMu.Lock()
	defer service.candidateMu.Unlock()
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}
	composePath, environmentPath := service.candidatePaths(config)
	for _, path := range []string{composePath, environmentPath} {
		if err := regularFile(path); err != nil {
			return errors.New("prepared signed deployment is unavailable")
		}
	}
	if err := replaceFromFile(composePath, config.ComposeFile, 0o640); err != nil {
		return fmt.Errorf("activate managed Compose file: %w", err)
	}
	if err := replaceFromFile(environmentPath, config.EnvironmentFile, 0o640); err != nil {
		return fmt.Errorf("activate release environment: %w", err)
	}
	config.ReleaseSequence = release.Sequence
	config.Version = release.Version
	encodedConfig, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	if err := replaceContents(filepath.Join(service.instanceDirectory(instanceID), "instance.yml"), encodedConfig, 0o640); err != nil {
		return fmt.Errorf("activate instance configuration: %w", err)
	}
	if err := replaceContents(filepath.Join(config.Root, "version.json"), release.VersionDocument, 0o640); err != nil {
		return fmt.Errorf("activate installed version marker: %w", err)
	}
	return nil
}

func (service *Service) Rollback(ctx context.Context, instanceID string, request recovery.RestoreRequest) error {
	recoveryPointID := request.PointID
	if !recoveryIDPattern.MatchString(recoveryPointID) {
		return errors.New("recovery point identifier is invalid")
	}
	config, err := service.loadConfigForRecovery(instanceID, recoveryPointID)
	if err != nil {
		return err
	}
	topologies, err := service.recoveryTopologies(config)
	if err != nil {
		return err
	}
	if service.Recoveries == nil {
		return errors.New("recovery point store is unavailable")
	}
	points, err := service.Recoveries.List(instanceID)
	if err != nil {
		return err
	}
	source := config
	for _, point := range points {
		if point.ID == recoveryPointID && point.Deployment != nil {
			source = *point.Deployment
			break
		}
	}
	if err := service.Recoveries.Validate(config, recoveryPointID); err != nil {
		return err
	}
	inspector := config
	tx, readErr := service.readTransaction(instanceID)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	if readErr == nil && tx.LayoutStarted && (tx.Status == "running" || tx.Status == "recovery_required") {
		inspector = tx.Candidate
	}
	if readErr == nil {
		if err := service.recordRestoreEvidence(ctx, &tx, request); err != nil {
			return err
		}
	}
	request, err = service.prepareExplicitRestore(ctx, inspector, tx, request)
	if err != nil {
		return err
	}
	destination := infrastructureConfig(source)
	seen := map[string]bool{}
	for _, topology := range topologies {
		infra := infrastructureConfig(topology)
		if infra.ComposeFile == destination.ComposeFile || seen[infra.ComposeFile] {
			continue
		}
		seen[infra.ComposeFile] = true
		if err := service.downInfrastructure(ctx, topology); err != nil {
			return err
		}
	}
	if err := service.Recoveries.Restore(ctx, config, request, postgresDatabase{config: source, runner: service.runner()}); err != nil {
		return err
	}
	if tx, err := service.readTransaction(instanceID); err == nil {
		tx.Status = "rolled_back"
		tx.Error = ""
		if err := service.saveTransaction(&tx); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (service *Service) ValidateRecoveryPoint(instanceID string, recoveryPointID string) error {
	if !recoveryIDPattern.MatchString(recoveryPointID) {
		return errors.New("recovery point identifier is invalid")
	}
	config, err := service.loadConfigForRecovery(instanceID, recoveryPointID)
	if err != nil {
		return err
	}
	if service.Recoveries == nil {
		return errors.New("recovery point store is unavailable")
	}

	return service.Recoveries.Validate(config, recoveryPointID)
}

func (service *Service) Resume(ctx context.Context, instanceID string) error {
	config, err := service.loadConfig(instanceID)
	if err != nil {
		return err
	}
	control := service.recoveryControl()
	if authority, readErr := control.Read(instanceID); readErr == nil {
		if authority.State.Phase != "ready" {
			if reopened, err := service.reopenUnchanged(ctx, config, authority); err != nil {
				return err
			} else if !reopened {
				return service.resumeRecovered(ctx, config, authority)
			}
		}
		// Starting the site ends every claim that its data is unchanged.
		if err := service.markSourceReopened(instanceID); err != nil {
			return err
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	} else if _, err := os.Lstat(filepath.Join(control.StateDir, "recovery-control", instanceID, "initialized")); !errors.Is(err, os.ErrNotExist) {
		return readErr
	}
	if config.Layout == LayoutBlueGreen {
		if err := service.startServices(ctx, infrastructureConfig(config), "postgres", "redis"); err != nil {
			return err
		}
		if err := service.command(ctx, infrastructureConfig(config), "up", "-d", "--wait", "postgres", "redis"); err != nil {
			return err
		}
		if err := service.command(ctx, config, "run", "--rm", "--no-deps", "--entrypoint", "php", "-e", "AUTO_MIGRATE=false", "-e", "AUTO_INSTALL_ONCE=false", "init", "artisan", "up"); err != nil {
			return err
		}
		services, err := applicationServices(config.ComposeFile)
		if err != nil {
			return err
		}
		if err := service.startServices(ctx, config, services...); err != nil {
			return err
		}
		if _, err := service.switchIngress(ctx, config, config.ReleaseSequence, true); err != nil {
			return err
		}
		if err := service.resumeFrozenSchedulers(ctx, config); err != nil {
			return err
		}
		return service.waitHTTP(ctx, config)
	}
	managedServices, err := resumeServices(config.ComposeFile)
	if err != nil {
		return fmt.Errorf("select managed services: %w", err)
	}
	arguments, err := service.runtimeArguments(config)
	if err != nil {
		return err
	}
	if err := service.runner().Run(ctx, nil, io.Discard, "docker", append(arguments, "run", "--rm", "--no-deps", "init", "php", "artisan", "up")...); err != nil {
		return fmt.Errorf("disable maintenance mode: %w", err)
	}
	if err := service.runner().Run(ctx, nil, io.Discard, "docker", "rm", "-f", "geoflow-system-update-queue-prod"); err != nil && !strings.Contains(err.Error(), "No such container") {
		return fmt.Errorf("remove retired application update executor: %w", err)
	}
	// Compose reuses stopped containers without undoing the drain's restart=no.
	// Restore persistent services before resuming; init must remain a one-off.
	persistent := make([]string, 0, len(managedServices))
	for _, name := range managedServices {
		if name != "init" {
			persistent = append(persistent, name)
		}
	}
	ids, err := service.containerIDs(ctx, config, persistent...)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := service.runner().Run(ctx, nil, io.Discard, "docker", append([]string{"update", "--restart=unless-stopped"}, ids...)...); err != nil {
			return fmt.Errorf("restore managed restart policies: %w", err)
		}
	}
	startArguments := append(arguments, "up", "-d", "--remove-orphans", "--wait", "--wait-timeout", "180")
	startArguments = append(startArguments, managedServices...)
	if err := service.runner().Run(ctx, nil, io.Discard, "docker", startArguments...); err != nil {
		return fmt.Errorf("start managed deployment: %w", err)
	}
	return service.resumeFrozenSchedulers(ctx, config)
}

func resumeServices(composePath string) ([]string, error) {
	info, err := os.Lstat(composePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 1024*1024 {
		return nil, errors.New("managed Compose file is unavailable")
	}
	contents, err := os.ReadFile(composePath)
	if err != nil {
		return nil, err
	}
	var document struct {
		Services map[string]yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(contents, &document); err != nil {
		return nil, err
	}
	required := map[string]struct{}{
		"postgres": {}, "redis": {}, "init": {}, "app": {}, "web": {}, "queue": {},
		"knowledge-queue": {}, "scheduler": {}, "reverb": {},
	}
	services := make([]string, 0, len(document.Services))
	for name := range document.Services {
		if !composeServicePattern.MatchString(name) {
			return nil, fmt.Errorf("managed Compose contains invalid service name %q", name)
		}
		if name == "system-update-queue" {
			continue
		}
		delete(required, name)
		services = append(services, name)
	}
	if len(required) > 0 {
		missing := make([]string, 0, len(required))
		for name := range required {
			missing = append(missing, name)
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("managed Compose is missing required services: %s", strings.Join(missing, ", "))
	}
	sort.Strings(services)

	return services, nil
}

func (service *Service) Verify(ctx context.Context, instanceID string) error {
	control := service.recoveryControl()
	if authority, readErr := control.Read(instanceID); readErr == nil && authority.State.Phase != "ready" {
		if authority.State.Phase != "http_ready" || authority.PreparationSHA256 == "" || authority.RedisManifestSHA256 == "" {
			return errors.New("recovery validation remains incomplete")
		}
		config, err := service.loadConfig(instanceID)
		if err != nil {
			return err
		}
		return service.checkHTTP(ctx, config)
	} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	} else if readErr != nil {
		if _, err := os.Lstat(filepath.Join(control.StateDir, "recovery-control", instanceID, "initialized")); !errors.Is(err, os.ErrNotExist) {
			return readErr
		}
	}
	if service.Doctor == nil {
		return errors.New("deployment diagnostics are unavailable")
	}
	report := service.Doctor.Run(ctx, instanceID)
	if report.Status != doctor.StatusPass {
		messages := make([]string, 0)
		for _, check := range report.Checks {
			if check.Status == doctor.StatusFail {
				messages = append(messages, check.ID+": "+check.Message)
			}
		}
		return fmt.Errorf("deployment verification returned %s: %s", report.Status, strings.Join(messages, "; "))
	}
	return nil
}

func (service *Service) ListRecoveryPoints(instanceID string) ([]recovery.Point, error) {
	if service.Recoveries == nil {
		return nil, errors.New("recovery point store is unavailable")
	}
	return service.Recoveries.List(instanceID)
}

func (service *Service) writeCandidate(config instance.Config, release managed.Release) (string, string, error) {
	service.candidateMu.Lock()
	defer service.candidateMu.Unlock()
	postgresImage, redisImage, err := release.InfrastructureImages(config.PostgresMajor, config.RedisMajor)
	if err != nil {
		return "", "", err
	}
	contents, err := os.ReadFile(config.EnvironmentFile)
	if err != nil {
		return "", "", err
	}
	replacements := map[string]string{
		"GEOFLOW_RELEASE_SEQUENCE": strconv.FormatUint(release.Sequence, 10),
		"GEOFLOW_VERSION":          release.Version,
		"GEOFLOW_APP_IMAGE":        release.AppImage,
		"GEOFLOW_WEB_IMAGE":        release.WebImage,
		"GEOFLOW_POSTGRES_IMAGE":   postgresImage,
		"GEOFLOW_REDIS_IMAGE":      redisImage,
	}
	updated, err := replaceEnvironmentValues(contents, replacements)
	if err != nil {
		return "", "", err
	}
	composePath, environmentPath := service.candidatePaths(config)
	if err := os.MkdirAll(filepath.Dir(composePath), 0o750); err != nil {
		return "", "", err
	}
	if err := replaceContents(composePath, release.ComposeTemplate, 0o640); err != nil {
		return "", "", err
	}
	if err := replaceContents(environmentPath, updated, 0o640); err != nil {
		return "", "", err
	}
	return composePath, environmentPath, nil
}

func replaceEnvironmentValues(contents []byte, replacements map[string]string) ([]byte, error) {
	seen := make(map[string]struct{}, len(replacements))
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	var output strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		key, _, found := strings.Cut(line, "=")
		if value, ok := replacements[key]; ok && found {
			if _, duplicate := seen[key]; duplicate {
				return nil, fmt.Errorf("release environment contains duplicate key %s", key)
			}
			seen[key] = struct{}{}
			line = key + "=" + value
		}
		output.WriteString(line)
		output.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(seen) != len(replacements) {
		return nil, errors.New("release environment is missing updater-managed keys")
	}
	return []byte(output.String()), nil
}

func (service *Service) loadConfig(instanceID string) (instance.Config, error) {
	return service.loadConfigForRecovery(instanceID, "")
}

func (service *Service) loadConfigForRecovery(instanceID string, recoveryPointID string) (instance.Config, error) {
	if !instanceIDPattern.MatchString(instanceID) {
		return instance.Config{}, errors.New("managed instance identifier is invalid")
	}
	stateDir := service.StateDir
	if stateDir == "" {
		stateDir = "/var/lib/geoflow-updater"
	}
	instanceDir := filepath.Join(stateDir, "instances", instanceID)
	path := filepath.Join(instanceDir, "instance.yml")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 1024*1024 {
		return instance.Config{}, errors.New("managed instance configuration is unavailable")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return instance.Config{}, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	decoder.KnownFields(true)
	var config instance.Config
	if err := decoder.Decode(&config); err != nil {
		return instance.Config{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return instance.Config{}, errors.New("managed instance configuration contains trailing YAML")
	}
	if config.SchemaVersion != 1 || config.ID != instanceID || config.Root == "" || config.ReleaseSequence == 0 || config.Version == "" {
		return instance.Config{}, errors.New("managed instance configuration is incomplete")
	}
	root := filepath.Clean(config.Root)
	if !filepath.IsAbs(root) || root == string(filepath.Separator) {
		return instance.Config{}, errors.New("managed instance root is unsafe")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return instance.Config{}, errors.New("managed instance root is unavailable or unsafe")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil || resolvedRoot != root {
		return instance.Config{}, errors.New("managed instance root no longer matches its enrolled path")
	}
	ownedPaths := []string{config.ComposeFile, config.EnvironmentFile, config.ControlToken}
	if config.Layout != "" && config.Layout != LayoutBlueGreen {
		return instance.Config{}, errors.New("unsupported managed layout")
	}
	if config.Layout == LayoutBlueGreen {
		if !validSlot(config.ActiveSlot) {
			return instance.Config{}, errors.New("invalid active slot")
		}
		if filepath.Dir(config.ComposeFile) != filepath.Join(instanceDir, "slots", config.ActiveSlot) {
			return instance.Config{}, errors.New("active slot path mismatch")
		}
		ownedPaths = append(ownedPaths, config.InfraComposeFile, config.InfraEnvironmentFile)
	}
	resolvedInstanceDir, err := filepath.EvalSymlinks(instanceDir)
	if err != nil {
		return instance.Config{}, err
	}
	for _, ownedPath := range ownedPaths {
		relative, err := filepath.Rel(instanceDir, filepath.Clean(ownedPath))
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return instance.Config{}, errors.New("managed instance path escapes its state directory")
		}
		if resolved, err := filepath.EvalSymlinks(ownedPath); err != nil || resolved != filepath.Join(resolvedInstanceDir, relative) {
			return instance.Config{}, errors.New("managed instance path contains a symbolic link")
		}
		if err := regularFile(ownedPath); err != nil {
			return instance.Config{}, errors.New("managed instance file is unavailable or unsafe")
		}
	}
	for _, siteFile := range []string{filepath.Join(root, ".env.prod"), filepath.Join(root, "version.json")} {
		if err := regularFile(siteFile); err != nil {
			return instance.Config{}, errors.New("managed site file is unavailable or unsafe")
		}
	}
	storagePath := filepath.Join(root, "storage")
	storageInfo, err := os.Lstat(storagePath)
	if errors.Is(err, os.ErrNotExist) && recoveryPointID != "" {
		storagePath = filepath.Join(root, ".geoflow-updater-storage-old-"+recoveryPointID)
		storageInfo, err = os.Lstat(storagePath)
	}
	if err != nil || !storageInfo.IsDir() || storageInfo.Mode()&os.ModeSymlink != 0 {
		return instance.Config{}, errors.New("managed storage directory is unavailable or unsafe")
	}
	config.Root = root
	return config, nil
}

func (service *Service) candidatePaths(config instance.Config) (string, string) {
	directory := filepath.Join(filepath.Dir(config.ComposeFile), "transaction")
	return filepath.Join(directory, "docker-compose.candidate.yml"), filepath.Join(directory, "release.candidate.env")
}

func (service *Service) runner() CommandRunner {
	if service.Runner != nil {
		return service.Runner
	}
	return RealRunner{}
}

func composeArguments(root string, environmentPath string, composePath string) []string {
	return []string{"compose", "--env-file", filepath.Join(root, ".env.prod"), "--env-file", environmentPath, "-f", composePath}
}

type postgresDatabase struct {
	config instance.Config
	runner CommandRunner
}

func (database postgresDatabase) Dump(ctx context.Context, writer io.Writer) error {
	config := infrastructureConfig(database.config)
	arguments := composeArguments(config.Root, config.EnvironmentFile, config.ComposeFile)
	arguments = append(arguments, "exec", "-T", "postgres", "sh", "-eu", "-c", `exec pg_dump --username="$POSTGRES_USER" --dbname="$POSTGRES_DB" --format=custom --create`)
	return database.runner.Run(ctx, nil, writer, "docker", arguments...)
}

func (database postgresDatabase) Restore(ctx context.Context, reader io.Reader) error {
	config := infrastructureConfig(database.config)
	arguments := composeArguments(config.Root, config.EnvironmentFile, config.ComposeFile)
	if err := database.runner.Run(ctx, nil, io.Discard, "docker", append(arguments, "up", "-d", "--wait", "postgres")...); err != nil {
		return fmt.Errorf("start database services for restore: %w", err)
	}
	arguments = append(arguments, "exec", "-T", "postgres", "sh", "-eu", "-c", `exec pg_restore --exit-on-error --clean --if-exists --create --username="$POSTGRES_USER" --dbname=postgres`)
	return database.runner.Run(ctx, reader, io.Discard, "docker", arguments...)
}

type RealRunner struct{}

func (RealRunner) Run(ctx context.Context, stdin io.Reader, stdout io.Writer, name string, arguments ...string) error {
	command := exec.CommandContext(ctx, name, arguments...)
	command.Stdin = stdin
	command.Stdout = stdout
	var stderr limitedBuffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message != "" {
			return fmt.Errorf("%w: %s", err, message)
		}
		return err
	}
	return nil
}

type limitedBuffer struct {
	contents bytes.Buffer
}

func (buffer *limitedBuffer) Write(contents []byte) (int, error) {
	written := len(contents)
	remaining := 64*1024 - buffer.contents.Len()
	if remaining > 0 {
		if len(contents) > remaining {
			contents = contents[:remaining]
		}
		_, _ = buffer.contents.Write(contents)
	}
	return written, nil
}

func (buffer *limitedBuffer) String() string { return buffer.contents.String() }

func regularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("path is not a regular file")
	}
	return nil
}

func replaceFromFile(source string, destination string, mode os.FileMode) error {
	contents, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return replaceContents(destination, contents, mode)
}

func replaceContents(path string, contents []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".geoflow-updater-")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(contents); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
