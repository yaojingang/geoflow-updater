package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/update"
)

type RecoveryOperations interface {
	PreviewReopen(context.Context, string) (update.ReopenPlan, error)
	Reopen(context.Context, string, string) (update.ReopenPlan, error)
}

var reopenLabels = map[string]string{
	"pause_tasks":               "content tasks to pause; start each one again when ready",
	"cancel_task_runs":          "unfinished task runs to cancel",
	"hold_articles":             "articles waiting to publish by themselves; publish them by hand",
	"fail_deliveries":           "unfinished deliveries to mark failed; check the channel before retrying",
	"close_handoffs":            "pending delivery handoffs to close; publish the article again if needed",
	"release_site_reservations": "hosted site reservations to release; retry the delivery or publish the article again",
	"hold_site_requests":        "waiting hosted site publications to stop; publish the article again if needed",
	"continue_knowledge_drafts": "knowledge drafts to continue",
	"continue_url_imports":      "URL imports to continue",
	"fail_topic_runs":           "interrupted topic runs to mark failed; retry them if needed",
	"fail_theme_replications":   "interrupted theme replications to mark failed; retry them if needed",
	"fail_visibility_runs":      "interrupted AI visibility runs to mark failed",
	"manual_publications":       "manual publications still open; check whether they were already posted",
}

func (app App) reopen(ctx context.Context, arguments []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("reopen", flag.ContinueOnError)
	flags.SetOutput(stderr)
	instanceID := flags.String("instance", "primary", "managed instance identifier")
	jsonOutput := flags.Bool("json", false, "emit stable JSON")
	dryRun := flags.Bool("dry-run", false, "show what reopening would change without applying it")
	planSHA256 := flags.String("plan-sha256", "", "apply the plan with this preview SHA-256")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *dryRun == (*planSHA256 != "") || (*planSHA256 != "" && !validPlanHash(*planSHA256)) {
		fmt.Fprintln(stderr, "reopen requires either --dry-run or --plan-sha256 from a reviewed preview")
		return 2
	}
	operations, ok := app.Operations.(RecoveryOperations)
	if !ok {
		fmt.Fprintln(stderr, "reopening a restored site is unavailable")
		return 1
	}
	var plan update.ReopenPlan
	var err error
	if *dryRun {
		plan, err = operations.PreviewReopen(ctx, *instanceID)
	} else {
		plan, err = operations.Reopen(ctx, *instanceID, *planSHA256)
	}
	if err != nil {
		if errors.Is(err, update.ErrNotHeld) {
			fmt.Fprintln(stderr, err)
		} else {
			fmt.Fprintf(stderr, "reopen failed: %v\n", err)
		}
		return 1
	}
	if *jsonOutput {
		if err := json.NewEncoder(stdout).Encode(plan); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if !*dryRun {
		fmt.Fprintf(stdout, "GEOFlow %s is open for writes and background work again.\n", plan.Version)
	}
	printReopenPlan(stdout, plan, *dryRun)
	return 0
}

func printReopenPlan(out io.Writer, plan update.ReopenPlan, preview bool) {
	stamp := func(value time.Time) string { return value.UTC().Format("2006-01-02 15:04:05 UTC") }
	fmt.Fprintf(out, "Restored version: %s\nRecovery point: %s, taken %s\nRestored: %s\n", plan.Version, plan.RecoveryPointID, stamp(plan.RecoveryPointAt), stamp(plan.RestoredAt))
	if plan.SourceUnchanged {
		fmt.Fprintf(out, "The site never reopened after this recovery point, so nothing can repeat.\nQueued work that returns: %d Redis queues\n", plan.QuarantinedQueue)
	} else {
		fmt.Fprintf(out, "The site ran between these two times. Anything published then is missing from the restored data; check your channels for it.\n")
		fmt.Fprintf(out, "Old Redis queues that stay hidden: %d\n", plan.QuarantinedQueue)
		for _, group := range [][]update.ReopenItems{plan.Actions, plan.Checks} {
			for _, item := range group {
				if len(item.IDs) > 0 {
					label := reopenLabels[item.Name]
					if label == "" {
						label = item.Name
					}
					fmt.Fprintf(out, "%d %s: %s\n", len(item.IDs), label, shortIDs(item.IDs))
				}
			}
		}
	}
	if preview {
		fmt.Fprintf(out, "Nothing has changed yet. To apply exactly this plan:\ngeoflow-updater reopen --plan-sha256 %s\n", plan.PlanSHA256)
	}
}

func shortIDs(ids []int64) string {
	const shown = 20
	parts := make([]string, 0, shown+1)
	for index, id := range ids {
		if index == shown {
			parts = append(parts, fmt.Sprintf("and %d more (--json lists all)", len(ids)-shown))
			break
		}
		parts = append(parts, strconv.FormatInt(id, 10))
	}
	return strings.Join(parts, ", ")
}
