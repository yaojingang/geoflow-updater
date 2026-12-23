package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/authorization"
	"github.com/yaojingang/geoflow-updater/internal/coordination"
	"github.com/yaojingang/geoflow-updater/internal/deployment"
	"github.com/yaojingang/geoflow-updater/internal/doctor"
	"github.com/yaojingang/geoflow-updater/internal/enrollment"
	"github.com/yaojingang/geoflow-updater/internal/managed"
	"github.com/yaojingang/geoflow-updater/internal/operation"
	"github.com/yaojingang/geoflow-updater/internal/recovery"
	"github.com/yaojingang/geoflow-updater/internal/update"
)

type Installer interface {
	Install(context.Context, deployment.InstallRequest) (deployment.InstallResult, error)
}

type PlannedOperations interface {
	Preview(context.Context, string) (update.PlanSummary, error)
	StartUpdateWithOptions(string, update.Options) (operation.Operation, error)
	StartSwitchBack(string) (operation.Operation, error)
}

type Enroller interface {
	Enroll(context.Context, enrollment.Request) (enrollment.Result, error)
}

type Diagnostician interface {
	Run(context.Context, string) doctor.Report
}

type OperationController interface {
	StartUpdate(string) (operation.Operation, error)
	StartBackup(string) (operation.Operation, error)
	StartRollback(string, string) (operation.Operation, error)
	StartVerify(string) (operation.Operation, error)
	Current(string) (operation.Operation, error)
	Get(string, string) (operation.Operation, error)
	RecoveryPoints(string) ([]recovery.Point, error)
}

type AuthorizationProvisioner interface {
	Provision(string) (authorization.Provisioning, error)
}

type App struct {
	Stdout        io.Writer
	Stderr        io.Writer
	Version       string
	Enroller      Enroller
	Installer     Installer
	Doctor        Diagnostician
	Operations    OperationController
	Authorization AuthorizationProvisioner
	Serve         func(context.Context) error
}

func (app App) Run(ctx context.Context, arguments []string) int {
	stdout := app.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := app.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	if len(arguments) == 0 {
		app.usage(stderr)
		return 2
	}

	switch arguments[0] {
	case "install":
		return app.install(ctx, arguments[1:], stdout, stderr)
	case "enroll":
		return app.enroll(ctx, arguments[1:], stdout, stderr)
	case "doctor":
		return app.doctor(ctx, arguments[1:], stdout, stderr)
	case "serve":
		return app.serve(ctx, arguments[1:], stderr)
	case "update", "backup", "rollback", "switch-back", "verify":
		return app.operation(ctx, arguments[0], arguments[1:], stdout, stderr)
	case "reopen":
		return app.reopen(ctx, arguments[1:], stdout, stderr)
	case "request":
		return app.request(arguments[1:], stdout, stderr)
	case "recovery-points":
		return app.recoveryPoints(arguments[1:], stdout, stderr)
	case "authorization-uri":
		return app.authorizationURI(arguments[1:], stdout, stderr)
	case "protocol":
		fmt.Fprintln(stdout, managed.UpdaterProtocolVersion)
		return 0
	case "version":
		fmt.Fprintln(stdout, app.Version)
		return 0
	case "help", "--help", "-h":
		app.usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", arguments[0])
		app.usage(stderr)
		return 2
	}
}

func (app App) authorizationURI(arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("authorization-uri", flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance", "primary", "managed instance identifier")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "authorization-uri accepts no positional arguments")
		return 2
	}
	if app.Authorization == nil {
		fmt.Fprintln(stderr, "mutation authorization service is unavailable")
		return 1
	}
	provisioning, err := app.Authorization.Provision(*instanceID)
	if err != nil {
		fmt.Fprintf(stderr, "provision mutation authorization: %v\n", err)
		return 1
	}
	if len(provisioning.Factors) != 3 {
		fmt.Fprintln(stderr, "mutation authorization provisioning returned an invalid factor set")
		return 1
	}
	fmt.Fprintln(stdout, "Add these operation-specific URIs to an authenticator controlled by an authorized administrator:")
	for _, factor := range provisioning.Factors {
		fmt.Fprintf(stdout, "%s: %s\n", factor.Scope, factor.URI)
	}
	fmt.Fprintln(stdout, "Use the code from the matching update, backup, or rollback entry. Accepted codes are single-use.")

	return 0
}

func (app App) operation(ctx context.Context, command string, arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance", "primary", "managed instance identifier")
	recoveryPointID := flags.String("recovery-point", "", "recovery point identifier")
	jsonOutput := flags.Bool("json", false, "emit stable JSON")
	dryRun := flags.Bool("dry-run", false, "preview the verified upgrade plan without applying changes")
	allowMaintenance := flags.Bool("allow-maintenance", false, "allow the confirmed maintenance window")
	planSHA256 := flags.String("plan-sha256", "", "require this preview plan SHA-256")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if (command != "update" && (*dryRun || *allowMaintenance || *planSHA256 != "")) || (*planSHA256 != "" && !validPlanHash(*planSHA256)) || (*dryRun && (*allowMaintenance || *planSHA256 != "")) || flags.NArg() != 0 || (command == "rollback" && *recoveryPointID == "") || (command != "rollback" && *recoveryPointID != "") {
		fmt.Fprintf(stderr, "%s arguments are invalid\n", command)
		return 2
	}
	if app.Operations == nil {
		fmt.Fprintln(stderr, "updater operations are unavailable")
		return 1
	}
	if *dryRun {
		planned, ok := app.Operations.(PlannedOperations)
		if !ok {
			fmt.Fprintln(stderr, "upgrade preview is unavailable")
			return 1
		}
		preview, err := planned.Preview(ctx, *instanceID)
		if err != nil {
			fmt.Fprintf(stderr, "upgrade preview failed: %v\n", err)
			return 1
		}
		if *jsonOutput {
			if err := json.NewEncoder(stdout).Encode(preview); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		} else {
			fmt.Fprintf(stdout, "Upgrade %s: %s; layout change: %t; pending migrations: %d\nPlan SHA-256: %s\n", preview.TargetVersion, preview.Strategy, preview.LayoutChange, len(preview.PendingMigrations), preview.PlanSHA256)
		}
		return 0
	}
	var started operation.Operation
	var err error
	switch command {
	case "update":
		if planned, ok := app.Operations.(PlannedOperations); ok {
			started, err = planned.StartUpdateWithOptions(*instanceID, update.Options{AllowMaintenance: *allowMaintenance, ExpectedPlanSHA256: *planSHA256})
		} else if *allowMaintenance || *planSHA256 != "" {
			err = errors.New("planned updates are unavailable")
		} else {
			started, err = app.Operations.StartUpdate(*instanceID)
		}
	case "switch-back":
		if planned, ok := app.Operations.(PlannedOperations); ok {
			started, err = planned.StartSwitchBack(*instanceID)
		} else {
			err = errors.New("code switch-back is unavailable")
		}
	case "backup":
		started, err = app.Operations.StartBackup(*instanceID)
	case "rollback":
		started, err = app.Operations.StartRollback(*instanceID, *recoveryPointID)
	case "verify":
		started, err = app.Operations.StartVerify(*instanceID)
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s failed to start: %v\n", command, err)
		return 1
	}
	current, err := app.waitForOperation(ctx, *instanceID, started.ID)
	if err != nil {
		fmt.Fprintf(stderr, "%s wait failed: %v\n", command, err)
		return 1
	}
	if *jsonOutput {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(current); err != nil {
			fmt.Fprintf(stderr, "encode operation: %v\n", err)
			return 1
		}
	} else {
		fmt.Fprintf(stdout, "GEOFlow updater %s %s", command, current.Status)
		if current.RecoveryPointID != "" {
			fmt.Fprintf(stdout, " with recovery point %s", current.RecoveryPointID)
		}
		fmt.Fprintln(stdout)
		if current.Error != "" {
			fmt.Fprintln(stderr, current.Error)
		}
	}
	if current.Status != operation.StatusSucceeded {
		return 1
	}
	return 0
}

func (app App) waitForOperation(ctx context.Context, instanceID string, operationID string) (operation.Operation, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := app.Operations.Get(instanceID, operationID)
		if err == nil && current.CompletedAt != nil {
			return current, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return operation.Operation{}, err
		}
		select {
		case <-ctx.Done():
			return operation.Operation{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (app App) recoveryPoints(arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("recovery-points", flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance", "primary", "managed instance identifier")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || app.Operations == nil {
		fmt.Fprintln(stderr, "recovery-points arguments or service are invalid")
		return 2
	}
	points, err := app.Operations.RecoveryPoints(*instanceID)
	if err != nil {
		fmt.Fprintf(stderr, "list recovery points: %v\n", err)
		return 1
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(points); err != nil {
		fmt.Fprintf(stderr, "encode recovery points: %v\n", err)
		return 1
	}
	return 0
}

func (app App) enroll(ctx context.Context, arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("enroll", flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance-id", "primary", "managed instance identifier")
	instanceRoot := flags.String("instance-root", "", "absolute GEOFlow deployment root")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || strings.TrimSpace(*instanceRoot) == "" {
		fmt.Fprintln(stderr, "enroll requires --instance-root and accepts no positional arguments")
		return 2
	}
	if app.Enroller == nil {
		fmt.Fprintln(stderr, "enrollment service is unavailable")
		return 1
	}
	result, err := app.Enroller.Enroll(ctx, enrollment.Request{InstanceID: *instanceID, Root: *instanceRoot})
	if err != nil {
		fmt.Fprintf(stderr, "enrollment failed: %v\n", err)
		return 1
	}
	version := result.Instance.Version
	if version == "" {
		version = "trusted current release"
	}
	fmt.Fprintf(stdout, "Enrolled GEOFlow instance %s at %s using %s.\n", *instanceID, *instanceRoot, version)
	composePrefix := fmt.Sprintf(
		"docker compose --env-file %s --env-file %s -f %s",
		shellQuote(result.Instance.Root+"/.env.prod"),
		shellQuote(result.Instance.EnvironmentFile),
		shellQuote(result.Instance.ComposeFile),
	)
	fmt.Fprintf(stdout, "Before handover, confirm every GEOFlow queue is idle. Pending jobs stored in the legacy Redis container may be lost when that container stops.\n")
	fmt.Fprintf(stdout, "Complete the planned handover. The first command stops the standard production project before its database volume is attached to the signed deployment:\n%s down --remove-orphans\n%s up -d --remove-orphans\n", composePrefix, composePrefix)
	fmt.Fprintf(stdout, "Provision the administrator-held mutation factor:\ngeoflow-updater authorization-uri --instance %s\n", *instanceID)
	fmt.Fprintf(stdout, "Then verify it:\ngeoflow-updater doctor --instance %s\n", *instanceID)
	return 0
}

func shellQuote(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\r\n'\"\\$`!&;|<>()[]{}*?") {
		return value
	}

	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (app App) doctor(ctx context.Context, arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance", "primary", "managed instance identifier")
	jsonOutput := flags.Bool("json", false, "emit a stable JSON report")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "doctor accepts no positional arguments")
		return 2
	}
	if app.Doctor == nil {
		fmt.Fprintln(stderr, "doctor service is unavailable")
		return 1
	}
	report := app.Doctor.Run(ctx, *instanceID)
	if *jsonOutput {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			fmt.Fprintf(stderr, "encode doctor report: %v\n", err)
			return 1
		}
	} else {
		fmt.Fprintf(stdout, "GEOFlow Updater doctor: %s\n", report.Status)
		for _, check := range report.Checks {
			fmt.Fprintf(stdout, "[%s] %s: %s\n", check.Status, check.ID, check.Message)
		}
	}
	if report.Status == doctor.StatusFail {
		return 1
	}

	return 0
}

func (app App) serve(ctx context.Context, arguments []string, stderr io.Writer) int {
	if len(arguments) != 0 {
		fmt.Fprintln(stderr, "serve accepts no arguments")
		return 2
	}
	if app.Serve == nil {
		fmt.Fprintln(stderr, "agent server is unavailable")
		return 1
	}
	if err := app.Serve(ctx); err != nil {
		fmt.Fprintf(stderr, "agent server failed: %v\n", err)
		return 1
	}

	return 0
}

func (app App) usage(writer io.Writer) {
	fmt.Fprintln(writer, "Usage: geoflow-updater <install|enroll|doctor|authorization-uri|update|backup|rollback|reopen|switch-back|verify|recovery-points|request|serve|protocol|version>")
}

func validPlanHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'f') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func (app App) install(ctx context.Context, arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	id := flags.String("instance", "primary", "managed instance identifier")
	root := flags.String("root", "", "absolute deployment root")
	url := flags.String("url", "", "public HTTPS application URL")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || strings.TrimSpace(*root) == "" || strings.TrimSpace(*url) == "" {
		fmt.Fprintln(stderr, "install requires --root and --url")
		return 2
	}
	if app.Installer == nil {
		fmt.Fprintln(stderr, "installation service is unavailable")
		return 1
	}
	result, err := app.Installer.Install(ctx, deployment.InstallRequest{InstanceID: *id, Root: *root, URL: *url})
	if err != nil {
		fmt.Fprintf(stderr, "installation failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Installed GEOFlow instance %s at %s. Credentials are stored in %s.\n", result.Instance.ID, result.Instance.Root, result.CredentialsFile)
	return 0
}

// request reads the host authority and never submits or reconciles an action.
func (app App) request(args []string, stdout, stderr io.Writer) int {
	if len(args) == 2 && args[1] == "--json" {
		args = args[:1]
	}
	if len(args) != 1 || !coordination.ValidRequestID(args[0]) {
		fmt.Fprintln(stderr, "usage: geoflow-updater request REQUEST_ID [--json]")
		return 2
	}
	reader, ok := app.Operations.(interface {
		Request(string, string) (coordination.Receipt, error)
	})
	if !ok {
		fmt.Fprintln(stderr, "request receipts are unavailable")
		return 1
	}
	receipt, err := reader.Request("primary", args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err = json.NewEncoder(stdout).Encode(receipt); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var op operation.Operation
	if len(receipt.Operation) > 0 {
		if err = json.Unmarshal(receipt.Operation, &op); err != nil {
			return 1
		}
	}
	if receipt.BackgroundStatus == "held" || op.Status == operation.StatusFailed || op.Status == operation.StatusRolledBack || op.Status == operation.StatusRecoveryRequired {
		return 1
	}
	return 0
}
