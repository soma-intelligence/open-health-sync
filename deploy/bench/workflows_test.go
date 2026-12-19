// SPDX-License-Identifier: AGPL-3.0-only

package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// RunsOnRouted is the one runs-on value a job that may use the VM can have.
// The kill switch is the repository variable BENCH_RUNNER; only events whose
// code is trusted (push, schedule, manual run, same-repository pull request)
// reach the VM, everything else falls back to a GitHub-hosted runner.
const RunsOnRouted = `${{ (vars.BENCH_RUNNER == 'on' && (github.event_name == 'push' || github.event_name == 'schedule' || github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository))) && fromJSON('["self-hosted","linux","x64","bench"]') || 'ubuntu-24.04' }}`

type job struct {
	RunsOn         any `yaml:"runs-on"`
	TimeoutMinutes int `yaml:"timeout-minutes"`
}

type workflow struct {
	On   any            `yaml:"on"`
	Jobs map[string]job `yaml:"jobs"`
}

func loadWorkflows(t *testing.T) map[string]workflow {
	t.Helper()
	files, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	out := map[string]workflow{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w workflow
		if err := yaml.Unmarshal(b, &w); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[filepath.Base(f)] = w
	}
	return out
}

// runsOn flattens a runs-on value (string, list or map) into one string.
func runsOn(j job) string {
	if s, ok := j.RunsOn.(string); ok {
		return s
	}
	return fmt.Sprint(j.RunsOn)
}

// triggers returns the event names of a workflow whatever the shape of "on".
func triggers(w workflow) map[string]bool {
	out := map[string]bool{}
	switch v := w.On.(type) {
	case string:
		out[v] = true
	case []any:
		for _, e := range v {
			out[fmt.Sprint(e)] = true
		}
	case map[string]any:
		for e := range v {
			out[e] = true
		}
	}
	return out
}

func routedJobs(wfs map[string]workflow) []string {
	var ids []string
	for name, w := range wfs {
		for id, j := range w.Jobs {
			if runsOn(j) == RunsOnRouted {
				ids = append(ids, name+"/"+id)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func TestSelfHostedOnlyThroughRouting(t *testing.T) {
	for name, w := range loadWorkflows(t) {
		for id, j := range w.Jobs {
			if strings.Contains(runsOn(j), "self-hosted") && runsOn(j) != RunsOnRouted {
				t.Errorf("%s/%s uses self-hosted outside the routing expression", name, id)
			}
		}
	}
}

func TestRoutedJobs(t *testing.T) {
	got := strings.Join(routedJobs(loadWorkflows(t)), ",")
	want := "e2e-docker.yml/console-ui,e2e-docker.yml/quickstart"
	if got != want {
		t.Errorf("routed jobs = %q, want %q", got, want)
	}
}

func TestRoutingNeverReachesVMForOtherEvents(t *testing.T) {
	if strings.Contains(RunsOnRouted, "!=") {
		t.Error("RunsOnRouted must allow-list events, never deny-list them")
	}
	for name, w := range loadWorkflows(t) {
		tr := triggers(w)
		for _, ev := range []string{"pull_request_target", "workflow_run", "issue_comment"} {
			if !tr[ev] {
				continue
			}
			for id, j := range w.Jobs {
				if runsOn(j) == RunsOnRouted {
					t.Errorf("%s/%s is routed but the workflow triggers on %s", name, id, ev)
				}
			}
		}
	}
}

func TestRoutedJobsHaveKillSwitch(t *testing.T) {
	if !strings.HasPrefix(RunsOnRouted, "${{ (vars.BENCH_RUNNER == 'on' && ") {
		t.Error("RunsOnRouted must start with the BENCH_RUNNER kill switch")
	}
}

func TestRoutedJobsHaveTimeout(t *testing.T) {
	wfs := loadWorkflows(t)
	for _, key := range routedJobs(wfs) {
		name, id, _ := strings.Cut(key, "/")
		if m := wfs[name].Jobs[id].TimeoutMinutes; m < 1 || m > 60 {
			t.Errorf("%s: timeout-minutes = %d, want 1..60", key, m)
		}
	}
}
