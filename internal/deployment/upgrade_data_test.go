package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"github.com/yaojingang/geoflow-updater/internal/managed"
)

func TestSiteDataProblemsAreReportedWhileTheSiteIsOpen(t *testing.T) {
	const (
		backfill = "geoflow:backfill-ai-quality-retrieval"
		images   = "geoflow:managed-images:readiness"
		audit    = "geoflow:security-audit"
	)
	release := testRelease(t, false)
	plan, err := release.Plan()
	if err != nil {
		t.Fatal(err)
	}
	plan.Steps = nil
	for _, kind := range []string{"migrate", "managed_images", "retrieval_backfill", "security_audit"} {
		plan.Steps = append(plan.Steps, managed.UpgradeStep{ID: kind, Kind: kind, Phase: "apply", TimeoutSeconds: 30})
	}
	if release.UpgradePlan, err = json.Marshal(plan); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("exit status 1")
	for _, test := range []struct {
		name    string
		outputs map[string]string
		want    []string
	}{
		{"ready", nil, nil},
		{"deferred task", map[string]string{backfill: `{"status":"fail","counts":{"tasks":3,"tasks_deferred":2}}`}, []string{"2 tasks", backfill}},
		{"the upgrade can finish the backfill", map[string]string{backfill: `{"status":"fail","counts":{"tasks":3,"tasks_deferred":0}}`}, nil},
		{"image records", map[string]string{images: `{"status":"fail","terminal":1}`}, []string{images}},
		{"audit finding", map[string]string{audit: `{"status":"findings","findings":[{"code":"MANAGED_REGISTRY_ORPHAN","count":4}]}`}, []string{"MANAGED_REGISTRY_ORPHAN (4)", audit}},
		{"settings are judged from the file", map[string]string{audit: `{"status":"findings","findings":[{"code":"OUTBOUND_PRIVATE_TARGETS_CONFIGURED","count":1}]}`}, nil},
		{"every problem at once", map[string]string{
			backfill: `{"status":"fail","counts":{"tasks_deferred":1}}`,
			audit:    `{"status":"findings","findings":[{"code":"IDEMPOTENCY_EXPIRED_RESERVATION","count":1}]}`,
		}, []string{"1 tasks", "IDEMPOTENCY_EXPIRED_RESERVATION (1)"}},
		{"command missing in an older source", map[string]string{backfill: "There are no commands defined", audit: ""}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			ran := []string{}
			service := &Service{Runner: functionRunner(func(_ context.Context, _ io.Reader, out io.Writer, _ string, args ...string) error {
				at := slices.Index(args, "artisan")
				if at < 0 || !slices.Contains(args, "exec") || !(slices.Contains(args, "--verify") || slices.Contains(args, "--dry-run") || args[at+1] == audit) {
					t.Fatalf("site data check must stay read-only on the running app: %v", args)
				}
				ran = append(ran, args[at+1])
				output, broken := test.outputs[args[at+1]]
				if !broken {
					_, _ = io.WriteString(out, `{"status":"pass"}`)
					return nil
				}
				_, _ = io.WriteString(out, output)
				return failed
			})}
			err := service.checkSiteData(context.Background(), instance.Config{ID: "primary", Root: "/site"}, release)
			if !slices.Equal(ran, []string{images, backfill, audit}) {
				t.Fatalf("ran %v: %v", ran, err)
			}
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("rejected a site that can upgrade: %v", err)
				}
				return
			}
			for _, want := range test.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestSiteDataCheckStopsWithTheOperation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	service := &Service{Runner: functionRunner(func(context.Context, io.Reader, io.Writer, string, ...string) error {
		cancel()
		return context.Canceled
	})}
	if err := service.checkSiteData(ctx, instance.Config{ID: "primary", Root: "/site"}, auditedRelease(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}
