package deployment

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yaojingang/geoflow-updater/internal/instance"
)

func TestEachSlotNamesItsOwnComposeProject(t *testing.T) {
	ctx := context.Background()
	service := &Service{StateDir: canonicalTemp(t), Runner: &recordingRunner{}, Chown: func(string, int, int) error { return nil }}
	directory, release := service.instanceDirectory("primary"), testRelease(t, true)
	source := instance.Config{SchemaVersion: 1, ID: "primary", Root: canonicalTemp(t), EnvironmentFile: filepath.Join(directory, "release.env"), PostgresMajor: "18", RedisMajor: "8"}
	writeTest(t, source.EnvironmentFile, []byte("GEOFLOW_RELEASE_SEQUENCE=7\nGEOFLOW_VERSION=3.0.0\nGEOFLOW_APP_IMAGE=a\nGEOFLOW_WEB_IMAGE=w\nGEOFLOW_POSTGRES_IMAGE=p\nGEOFLOW_REDIS_IMAGE=r\n"))
	project := func(path string) string {
		t.Helper()
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, line := range strings.Split(string(contents), "\n") {
			if value, named := strings.CutPrefix(line, "COMPOSE_PROJECT_NAME="); named {
				found = append(found, value)
			}
		}
		return strings.Join(found, ",")
	}
	// Each slot copies the release environment of the previous one.
	for _, step := range []struct{ slot, directory, want string }{
		{"", "single-stack", ""},
		{"blue", "slots/blue", "geoflow-primary-blue"},
		{"green", "slots/green", "geoflow-primary-green"},
		{"blue", "slots/blue", "geoflow-primary-blue"},
	} {
		prepared, err := service.prepareRelease(ctx, source, release, filepath.Join(directory, step.directory), step.slot)
		if err != nil {
			t.Fatal(err)
		}
		if got := project(prepared.EnvironmentFile); got != step.want {
			t.Errorf("slot %q names project %q, want %q", step.slot, got, step.want)
		}
		source = prepared
	}

	// A new name for a running database would start a second one on its files.
	source.InfraComposeFile, source.InfraEnvironmentFile = filepath.Join(directory, "infra", "docker-compose.yml"), filepath.Join(directory, "infra", "release.env")
	if err := service.installInfrastructure(ctx, source, source, release, true); err != nil {
		t.Fatal(err)
	}
	if got := project(source.InfraEnvironmentFile); got != "" {
		t.Errorf("infrastructure was moved to project %q", got)
	}
}

func TestSlotIsBusyUnderAnyProjectName(t *testing.T) {
	for _, test := range []struct {
		name, project, files string
		busy                 bool
	}{
		{"idle", "", "/state/instances/primary/slots/green/docker-compose.yml,/state/instances/primary/slots/green/recovery-runtime.yml\n/srv/other/docker-compose.yml\n", false},
		{"own project", "0123456789ab\n", "", true},
		{"site project", "", "/srv/other/docker-compose.yml\n/state/instances/primary/slots/blue/docker-compose.yml,/state/instances/primary/slots/blue/recovery-runtime.yml\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &Service{StateDir: "/state", Runner: functionRunner(func(_ context.Context, _ io.Reader, out io.Writer, _ string, args ...string) error {
				answer := test.files
				if slices.Contains(args, "label=com.docker.compose.project=geoflow-primary-blue") {
					answer = test.project
				}
				_, err := io.WriteString(out, answer)
				return err
			})}
			if err := service.ensureSlotFree(context.Background(), instance.Config{ID: "primary", ActiveSlot: "green"}, "blue"); (err != nil) != test.busy {
				t.Fatalf("busy = %v, want %v", err, test.busy)
			}
		})
	}
}

// Every GEOFlow role as a process that waits and exits on the drain signals.
func waitingTemplate() []byte {
	var template strings.Builder
	template.WriteString("services:\n")
	for _, name := range []string{"postgres", "redis", "init", "app", "web", "reverb", "queue", "knowledge-queue", "scheduler"} {
		fmt.Fprintf(&template, "  %s:\n    image: nginx:1.31.1-alpine\n    entrypoint: [\"sh\", \"-c\", \"trap 'exit 0' TERM QUIT; while :; do sleep 0.2; done\"]\n    restart: unless-stopped\n", name)
	}
	return []byte(template.String())
}

// Recovery control only accepts the instance ID "primary", so rename its Compose
// objects in the generated files and commands. A site enrolled on the machine that
// runs the test is never touched.
func renamedRunner(stateDir, prefix string) functionRunner {
	return func(ctx context.Context, in io.Reader, out io.Writer, name string, args ...string) error {
		renamed := make([]string, len(args))
		for index, argument := range args {
			renamed[index] = strings.ReplaceAll(argument, "geoflow-primary-", prefix+"-")
			if index > 0 && (args[index-1] == "-f" || args[index-1] == "--env-file") && inside(stateDir, argument) {
				contents, err := os.ReadFile(argument)
				if err != nil {
					return err
				}
				if err := os.WriteFile(argument, bytes.ReplaceAll(contents, []byte("geoflow-primary-"), []byte(prefix+"-")), 0600); err != nil {
					return err
				}
			}
		}
		return RealRunner{}.Run(ctx, in, out, name, renamed...)
	}
}

// The site's .env.prod comes from Core's example, which names a Compose project.
// Compose prefers that name to the one in the generated slot files.
func TestDockerIngressSlotsIgnoreTheSiteProjectName(t *testing.T) {
	if os.Getenv("GEOFLOW_DOCKER_TEST") != "1" {
		t.Skip("set GEOFLOW_DOCKER_TEST=1 to start real Compose slots")
	}
	for _, test := range []struct {
		name string
		// Slots written before the fix keep running under the site's name.
		earlierSource bool
	}{{"slots of this version", false}, {"source started by an earlier version", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			prefix := fmt.Sprintf("geoflow-slots-test-%d", time.Now().UnixNano())
			shared := prefix + "-site"
			docker := func(args ...string) string {
				t.Helper()
				out, err := exec.Command("docker", args...).CombinedOutput()
				if err != nil {
					t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			networks := []string{prefix + "-data", prefix + "-edge"}
			t.Cleanup(func() {
				for _, project := range []string{shared, prefix + "-blue", prefix + "-green"} {
					ids, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=com.docker.compose.project="+project).Output()
					if len(bytes.TrimSpace(ids)) > 0 {
						_ = exec.Command("docker", append([]string{"rm", "-f"}, strings.Fields(string(ids))...)...).Run()
					}
					_ = exec.Command("docker", "network", "rm", project+"_app").Run()
				}
				_ = exec.Command("docker", append([]string{"network", "rm"}, networks...)...).Run()
			})
			for _, network := range networks {
				docker("network", "create", network)
			}

			service := &Service{StateDir: canonicalTemp(t), Chown: func(string, int, int) error { return nil }}
			service.Runner = renamedRunner(service.StateDir, prefix)
			root, directory := canonicalTemp(t), service.instanceDirectory("primary")
			release := testRelease(t, true)
			release.ComposeTemplate = waitingTemplate()
			writeTest(t, filepath.Join(root, ".env.prod"), []byte("APP_NAME=GEOFlow\nCOMPOSE_PROJECT_NAME="+shared+"\n"))
			legacy := filepath.Join(directory, "release.env")
			writeTest(t, legacy, []byte("GEOFLOW_RELEASE_SEQUENCE=7\nGEOFLOW_VERSION=3.0.0\nGEOFLOW_APP_IMAGE=a\nGEOFLOW_WEB_IMAGE=w\nGEOFLOW_POSTGRES_IMAGE=p\nGEOFLOW_REDIS_IMAGE=r\n"))
			config := instance.Config{ID: "primary", Root: root, EnvironmentFile: legacy, PostgresMajor: "18", RedisMajor: "8"}

			prepare := func(source instance.Config, slot string) instance.Config {
				t.Helper()
				prepared, err := service.prepareRelease(ctx, source, release, filepath.Join(directory, "slots", slot), slot)
				if err != nil {
					t.Fatal(err)
				}
				return prepared
			}
			names := []string{"app", "web", "reverb", "queue"}
			start := func(slot instance.Config) []string {
				t.Helper()
				if err := service.startServices(ctx, slot, names...); err != nil {
					t.Fatal(err)
				}
				ids, err := service.containerIDs(ctx, slot, names...)
				if err != nil || len(ids) != len(names) {
					t.Fatalf("%s runs %v: %v", slot.ActiveSlot, ids, err)
				}
				return ids
			}
			running := func(ids []string) bool {
				out, err := exec.Command("docker", append([]string{"inspect", "--format={{.State.Running}}"}, ids...)...).Output()
				return err == nil && strings.Count(string(out), "true") == len(ids)
			}

			blue := prepare(config, "blue")
			if test.earlierSource {
				contents, err := os.ReadFile(blue.EnvironmentFile)
				if err != nil {
					t.Fatal(err)
				}
				lines := slices.DeleteFunc(strings.SplitAfter(string(contents), "\n"), func(line string) bool { return strings.HasPrefix(line, "COMPOSE_PROJECT_NAME=") })
				writeTest(t, blue.EnvironmentFile, []byte(strings.Join(lines, "")))
			}
			blueIDs := start(blue)
			green := prepare(blue, "green")
			greenIDs := start(green)
			if !running(blueIDs) {
				t.Error("starting the candidate slot replaced the slot that serves the site")
			}

			// The switch happened and blue still answers its last requests.
			if err := service.ensureSlotFree(ctx, green, "blue"); err == nil {
				t.Error("a slot with running containers was offered for reuse")
			}
			if err := service.drainServices(ctx, blue, names...); err != nil {
				t.Fatal(err)
			}
			if running(blueIDs[:1]) {
				t.Error("the old slot was not drained")
			}
			if !running(greenIDs) {
				t.Fatal("draining the old slot stopped the slot that serves the site")
			}
			if err := service.ensureSlotFree(ctx, green, "blue"); err != nil {
				t.Errorf("a drained slot cannot be reused: %v", err)
			}
		})
	}
}
