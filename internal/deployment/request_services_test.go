package deployment

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yaojingang/geoflow-updater/internal/instance"
	"gopkg.in/yaml.v3"
)

// requestServiceFixture answers container lookups with one stopped container per
// service and records what the updater starts and drains, in order.
func requestServiceFixture(t *testing.T, harness bool) (*Service, instance.Config, *[]string, *[]string) {
	t.Helper()
	directory := canonicalTemp(t)
	compose := "services:\n  app: {}\n  web: {}\n  reverb: {}\n  queue: {}\n  scheduler: {}\n"
	if harness {
		compose += "  harness: {}\n"
	}
	config := instance.Config{ID: "primary", Root: directory, ComposeFile: filepath.Join(directory, "compose.yml"), EnvironmentFile: filepath.Join(directory, "release.env")}
	writeTest(t, config.ComposeFile, []byte(compose))
	writeTest(t, config.EnvironmentFile, nil)
	started, drained := &[]string{}, &[]string{}
	runner := functionRunner(func(_ context.Context, _ io.Reader, out io.Writer, _ string, args ...string) error {
		switch {
		case slices.Contains(args, "up"):
			*started = append(*started, args[slices.Index(args, "180")+1:]...)
		case slices.Contains(args, "--quiet"):
			*drained = append(*drained, args[slices.Index(args, "--quiet")+1:]...)
		}
		return nil
	})
	return &Service{StateDir: canonicalTemp(t), Runner: runner}, config, started, drained
}

func TestHarnessOpensWithWebAndDrainsBeforeIt(t *testing.T) {
	for _, test := range []struct {
		name           string
		harness        bool
		start, drained []string
	}{
		{"declared", true, []string{"app", "reverb", "web", "harness"}, []string{"harness", "web", "reverb", "app"}},
		{"release before 3.3.1", false, []string{"app", "reverb", "web"}, []string{"web", "reverb", "app"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, config, started, drained := requestServiceFixture(t, test.harness)
			if err := service.startRequestServices(context.Background(), config); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(*started, test.start) {
				t.Errorf("started %v, want %v", *started, test.start)
			}
			*drained = nil
			if err := service.drainRequestServices(context.Background(), config, "web", "reverb", "app"); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(*drained, test.drained) {
				t.Errorf("drained %v, want %v", *drained, test.drained)
			}
			background, err := backgroundServices(config.ComposeFile)
			if err != nil || !slices.Equal(background, []string{"queue", "scheduler"}) {
				t.Errorf("background services = %v, %v", background, err)
			}
		})
	}
}

func TestHarnessStaysOutsideTheDataNetworkAndApplicationFiles(t *testing.T) {
	release := testRelease(t, true)
	app, _, err := renderTopology(release.ComposeTemplate, instance.Config{ID: "primary", ReleaseSequence: 8}, "green", "/state/instances/primary")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Services map[string]struct {
			User        string            `yaml:"user"`
			Entrypoint  []string          `yaml:"entrypoint"`
			Command     []string          `yaml:"command"`
			Volumes     []string          `yaml:"volumes"`
			Networks    map[string]any    `yaml:"networks"`
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(app, &document); err != nil {
		t.Fatal(err)
	}
	harness := document.Services[harnessService]
	if _, ok := harness.Networks["app"]; !ok || len(harness.Networks) != 1 || len(harness.Volumes) != 0 || harness.User != "33:33" {
		t.Fatalf("harness reaches more than its slot: %+v", harness)
	}
	if harness.Entrypoint == nil || len(harness.Entrypoint) != 0 || strings.Join(harness.Command, " ") != "node packages/geoflow-harness/dist/server.mjs" {
		t.Fatalf("harness must bypass the PHP entrypoint: %+v", harness)
	}
	// Enabling the feature stays the site's decision; the topology must not carry it.
	for name, service := range document.Services {
		for key := range service.Environment {
			if strings.HasPrefix(key, "GEOFLOW_AI_HARNESS_") || strings.HasSuffix(key, "HARNESS_SECRET") {
				t.Errorf("%s sets %s; harness must stay off by default", name, key)
			}
		}
	}
}
