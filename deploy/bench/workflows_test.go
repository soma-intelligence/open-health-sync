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
// are routed to the VM, everything else falls back to a GitHub-hosted runner.
// This only routes: a fork controls the workflow file of its pull request.
// The VM enforces trust with runner/job-started.sh.
const RunsOnRouted = `${{ (vars.BENCH_RUNNER == 'on' && (github.event_name == 'push' || github.event_name == 'schedule' || github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository))) && fromJSON('["self-hosted","linux","x64","bench"]') || 'ubuntu-24.04' }}`

type job struct {
	RunsOn         any `yaml:"runs-on"`
	TimeoutMinutes int `yaml:"timeout-minutes"`
}

type workflow struct {
	On   any            `yaml:"on"`
	Jobs map[string]job `yaml:"jobs"`
}

// workflowsDir is where loadWorkflows looks; a test points it elsewhere.
var workflowsDir = "../../.github/workflows"

func loadWorkflows(t *testing.T) map[string]workflow {
	t.Helper()
	var files []string
	for _, ext := range []string{"*.yml", "*.yaml"} {
		m, err := filepath.Glob(filepath.Join(workflowsDir, ext))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Fatalf("no workflows found in %s", workflowsDir)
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

// suspectRunsOn reports whether a runs-on value could reach a self-hosted
// runner other than through RunsOnRouted: any list or map (labels, group), or
// a string that mentions self-hosted or bench. A job that calls a reusable
// workflow has no runs-on (nil).
func suspectRunsOn(v any) bool {
	switch r := v.(type) {
	case nil:
		return false
	case string:
		if r == RunsOnRouted {
			return false
		}
		l := strings.ToLower(r)
		return strings.Contains(l, "self-hosted") || strings.Contains(l, "bench")
	default:
		return true
	}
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

func TestLoadWorkflowsReadsYAMLExtension(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sneaky.yaml"), []byte("on: push\njobs:\n  x:\n    runs-on: [self-hosted, bench]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := workflowsDir
	workflowsDir = dir
	defer func() { workflowsDir = old }()
	if _, ok := loadWorkflows(t)["sneaky.yaml"]; !ok {
		t.Error("a workflow with the .yaml extension is not checked")
	}
}

func TestSuspectRunsOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    any
		want bool
	}{
		{"hosted", "ubuntu-24.04", false},
		{"matrix", "${{ matrix.os }}", false},
		{"reusable workflow call", nil, false},
		{"routed", RunsOnRouted, false},
		{"self-hosted string", "self-hosted", true},
		{"bench label string", "bench", true},
		{"bench in an expression", "${{ github.event_name == 'push' && 'bench' || 'ubuntu-24.04' }}", true},
		{"list", []any{"ubuntu-24.04"}, true},
		{"self-hosted list", []any{"self-hosted", "linux"}, true},
		{"group map", map[string]any{"group": "default"}, true},
		{"labels map", map[string]any{"labels": "ubuntu-24.04"}, true},
	} {
		if got := suspectRunsOn(tc.v); got != tc.want {
			t.Errorf("%s: suspectRunsOn(%v) = %v, want %v", tc.name, tc.v, got, tc.want)
		}
	}
}

func TestSelfHostedOnlyThroughRouting(t *testing.T) {
	for name, w := range loadWorkflows(t) {
		for id, j := range w.Jobs {
			if suspectRunsOn(j.RunsOn) {
				t.Errorf("%s/%s: runs-on %v could reach a self-hosted runner outside the routing expression", name, id, j.RunsOn)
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
