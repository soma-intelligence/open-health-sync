// SPDX-License-Identifier: AGPL-3.0-only

package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type ciFile struct {
	Path        string `yaml:"path"`
	Content     string `yaml:"content"`
	Permissions string `yaml:"permissions"`
}

type ciUser struct {
	Name   string   `yaml:"name"`
	Groups []string `yaml:"groups"`
	Sudo   any      `yaml:"sudo"`
}

type ciConfig struct {
	Groups     any      `yaml:"groups"`
	Packages   []string `yaml:"packages"`
	Users      []any    `yaml:"users"`
	WriteFiles []ciFile `yaml:"write_files"`
	RunCmd     []any    `yaml:"runcmd"`
	Mounts     [][]any  `yaml:"mounts"`
	FSSetup    []struct {
		Label      string `yaml:"label"`
		Filesystem string `yaml:"filesystem"`
		Device     string `yaml:"device"`
	} `yaml:"fs_setup"`
}

func readCI(t *testing.T) (string, ciConfig) {
	t.Helper()
	b, err := os.ReadFile("cloud-init.yaml")
	if err != nil {
		t.Fatalf("read cloud-init.yaml: %v", err)
	}
	var c ciConfig
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatalf("parse cloud-init.yaml: %v", err)
	}
	return string(b), c
}

func (c ciConfig) file(t *testing.T, path string) string {
	t.Helper()
	for _, f := range c.WriteFiles {
		if f.Path == path {
			return f.Content
		}
	}
	t.Fatalf("write_files has no %s", path)
	return ""
}

func (c ciConfig) runcmd() string {
	var sb strings.Builder
	for _, r := range c.RunCmd {
		switch v := r.(type) {
		case string:
			sb.WriteString(v + "\n")
		case []any:
			for _, p := range v {
				sb.WriteString(p.(string) + " ")
			}
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func TestCloudInitData(t *testing.T) {
	raw, c := readCI(t)
	if len(c.FSSetup) != 1 || c.FSSetup[0].Device != "/dev/disk/azure/data/by-lun/0" ||
		c.FSSetup[0].Label != "data" || c.FSSetup[0].Filesystem != "ext4" {
		t.Fatalf("fs_setup = %+v", c.FSSetup)
	}
	found := false
	for _, m := range c.Mounts {
		if len(m) >= 4 && m[0] == "LABEL=data" && m[1] == "/data" && m[2] == "ext4" &&
			strings.Contains(m[3].(string), "nofail") && strings.Contains(m[3].(string), "noatime") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no LABEL=data /data ext4 defaults,noatime,nofail mount: %v", c.Mounts)
	}
	var daemon struct {
		DataRoot string          `json:"data-root"`
		Features map[string]bool `json:"features"`
	}
	if err := json.Unmarshal([]byte(c.file(t, "/etc/docker/daemon.json")), &daemon); err != nil {
		t.Fatalf("daemon.json is not valid JSON: %v", err)
	}
	if daemon.DataRoot != "/data/docker" {
		t.Fatalf("daemon.json data-root = %q, want /data/docker", daemon.DataRoot)
	}
	if v, ok := daemon.Features["containerd-snapshotter"]; !ok || v {
		t.Fatalf("daemon.json features[containerd-snapshotter] = %v (set %v), want false", v, ok)
	}
	for _, p := range []string{"docker.io", "docker-buildx", "docker-compose-v2", "git", "git-lfs", "jq", "curl", "iptables-persistent", "make"} {
		ok := false
		for _, q := range c.Packages {
			ok = ok || q == p
		}
		if !ok {
			t.Errorf("package %s missing", p)
		}
	}
	for _, want := range []string{`if [ -n "@@TS_AUTHKEY@@" ]`, "tailscale up --authkey=@@TS_AUTHKEY@@ --hostname=vm-wus-07", "/data/runner"} {
		if !strings.Contains(raw, want) {
			t.Errorf("cloud-init.yaml lacks %q", want)
		}
	}
	rc := c.runcmd()
	for _, want := range []string{"@@RUNNER_VERSION@@", "sha256sum -c", "@@RUNNER_SHA256@@", "chown -R runner", "/data/runner/bin/installdependencies.sh"} {
		if !strings.Contains(rc, want) {
			t.Errorf("runcmd lacks %q", want)
		}
	}
	if strings.Index(rc, "/data/runner/bin/installdependencies.sh") < strings.Index(rc, "tar -xzf /tmp/actions-runner.tar.gz") {
		t.Error("installdependencies.sh runs before the runner is extracted")
	}
}

// The Tailscale guard must not swallow a failed install: no `&&` list (set -e
// ignores a failure inside it) and no `curl | sh` (a failed download is lost).
func TestTailscaleGuardFailsLoudly(t *testing.T) {
	_, c := readCI(t)
	g, _ := c.RunCmd[1].(string)
	if !strings.HasPrefix(g, `if [ -n "@@TS_AUTHKEY@@" ]; then `) || !strings.HasSuffix(g, "; fi") {
		t.Fatalf("runcmd[1] is not the TS_AUTHKEY guard: %q", g)
	}
	for _, bad := range []string{"&&", "| sh", "|sh"} {
		if strings.Contains(g, bad) {
			t.Errorf("guard contains %q: %q", bad, g)
		}
	}
	for _, want := range []string{"curl -fsSL -o /tmp/tailscale-install.sh https://tailscale.com/install.sh;", "sh /tmp/tailscale-install.sh;", "tailscale up --authkey=@@TS_AUTHKEY@@ --hostname=vm-wus-07"} {
		if !strings.Contains(g, want) {
			t.Errorf("guard lacks %q", want)
		}
	}
}

// runcmd is one shell script: it must stop at the first failing step, and the
// box must be reachable over Tailscale before anything else can fail.
func TestRunCmdStopsOnError(t *testing.T) {
	_, c := readCI(t)
	if len(c.RunCmd) < 3 {
		t.Fatalf("runcmd too short: %v", c.RunCmd)
	}
	if c.RunCmd[0] != "set -eu" {
		t.Fatalf("runcmd[0] = %v, want \"set -eu\"", c.RunCmd[0])
	}
	if s, _ := c.RunCmd[1].(string); !strings.Contains(s, "https://tailscale.com/install.sh") {
		t.Errorf("runcmd[1] = %v, want the Tailscale install", c.RunCmd[1])
	}
	rc := c.runcmd()
	up := strings.Index(rc, "tailscale up")
	if up < 0 || up > strings.Index(rc, "systemctl restart docker") {
		t.Error("tailscale up must come before the docker restart")
	}
}

func TestRunnerStartSetsJobStartedHook(t *testing.T) {
	s := readFile(t, "runner/runner-start.sh")
	want := "export ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/lib/bench/job-started.sh"
	i := strings.Index(s, want)
	if i < 0 {
		t.Fatalf("runner-start.sh lacks %q", want)
	}
	if e := strings.Index(s, "exec /data/runner/run.sh"); e < 0 || e < i {
		t.Error("the hook variable must be exported before exec of the runner")
	}
}

func TestHookEnvFromPlaceholder(t *testing.T) {
	_, c := readCI(t)
	var perm string
	for _, f := range c.WriteFiles {
		if f.Path == "/etc/bench/hook.env" {
			perm = f.Permissions
		}
	}
	if got := c.file(t, "/etc/bench/hook.env"); strings.TrimSpace(got) != "BENCH_REPO=@@REPO_SLUG@@" {
		t.Errorf("hook.env = %q, want BENCH_REPO=@@REPO_SLUG@@", got)
	}
	if perm != "0644" {
		t.Errorf("hook.env permissions = %q, want 0644 (the runner user reads it)", perm)
	}
	rc := c.runcmd()
	if !strings.Contains(rc, "chmod 711 /etc/bench") || strings.Contains(rc, "chmod 700 /etc/bench") {
		t.Error("/etc/bench must be 711: the runner reads hook.env by name, never lists the directory")
	}
}

func TestUnitsRequireData(t *testing.T) {
	_, c := readCI(t)
	if !strings.Contains(c.file(t, "/etc/systemd/system/docker.service.d/data.conf"), "RequiresMountsFor=/data") {
		t.Fatal("docker drop-in lacks RequiresMountsFor=/data")
	}
	if !strings.Contains(readFile(t, "runner/bench-runner.service"), "RequiresMountsFor=/data") {
		t.Fatal("bench-runner.service lacks RequiresMountsFor=/data")
	}
}

func TestRunnerUnitMintsAsRoot(t *testing.T) {
	u := readFile(t, "runner/bench-runner.service")
	var pre []string
	for _, l := range strings.Split(u, "\n") {
		if strings.HasPrefix(l, "ExecStartPre=") {
			pre = append(pre, l)
		}
	}
	if len(pre) != 2 {
		t.Fatalf("want 2 ExecStartPre, got %v", pre)
	}
	if pre[0] != "ExecStartPre=+/usr/local/lib/bench/runner-clean.sh" ||
		pre[1] != "ExecStartPre=+/usr/local/lib/bench/runner-mint.sh" {
		t.Fatalf("ExecStartPre = %v (clean must come before mint, both with +)", pre)
	}
	for _, want := range []string{
		"User=runner",
		"After=docker.service network-online.target tailscaled.service",
		"ExecStart=/usr/local/lib/bench/runner-start.sh",
		"Restart=always",
		"RestartSec=5",
		"RestartSteps=10",
		"RestartMaxDelaySec=10min",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q", want)
		}
	}
}

func TestCloudInitNoSecret(t *testing.T) {
	raw, _ := readCI(t)
	if !strings.Contains(raw, "@@TS_AUTHKEY@@") {
		t.Fatal("placeholder @@TS_AUTHKEY@@ missing")
	}
	for _, re := range []string{`tskey-`, `-----BEGIN`, `ghs_`} {
		if regexp.MustCompile(re).MatchString(raw) {
			t.Errorf("cloud-init.yaml matches %s", re)
		}
	}
}

func TestUsersNoSudo(t *testing.T) {
	_, c := readCI(t)
	seen := map[string]bool{}
	for _, u := range c.Users {
		m, ok := u.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name != "runner" && name != "bench" {
			continue
		}
		seen[name] = true
		if _, has := m["sudo"]; has {
			t.Errorf("user %s has a sudo key", name)
		}
		if m["lock_passwd"] != true {
			t.Errorf("user %s password not locked", name)
		}
		// The docker group comes with the docker.io package, after users are
		// created: membership is added in runcmd, not here.
		if g, has := m["groups"]; has && strings.Contains(fmt.Sprint(g), "docker") {
			t.Errorf("user %s gets docker in users:, which runs before the package exists", name)
		}
	}
	if !seen["runner"] || !seen["bench"] {
		t.Fatalf("users seen: %v", seen)
	}
	if c.Groups != nil {
		t.Errorf("top-level groups: %v, want none (docker comes from the package)", c.Groups)
	}
	rc := c.runcmd()
	for _, u := range []string{"runner", "bench"} {
		if !strings.Contains(rc, "usermod -aG docker "+u+"\n") {
			t.Errorf("runcmd lacks usermod -aG docker %s", u)
		}
	}
}

func TestIMDSBlocked(t *testing.T) {
	raw, _ := readCI(t)
	for _, u := range []string{"runner", "bench"} {
		want := "iptables -A OUTPUT -d 169.254.169.254 -m owner --uid-owner " + u + " -j REJECT"
		if !strings.Contains(raw, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(raw, "iptables -I DOCKER-USER -d 169.254.169.254 -j REJECT") {
		t.Error("containers can reach the metadata service")
	}
	if !strings.Contains(raw, "netfilter-persistent save") {
		t.Error("rules are not persisted")
	}
}

func TestCloudInitInstallsFromRepo(t *testing.T) {
	_, c := readCI(t)
	rc := c.runcmd()
	for _, want := range []string{
		"go@@GO_VERSION@@.linux-amd64.tar.gz",
		"@@GO_SHA256@@",
		"/usr/local/go",
		"git clone --depth 1 --branch @@REPO_REF@@ @@REPO_URL@@ /opt/bench-src",
		"/opt/bench-src/deploy/bench/install.sh",
	} {
		if !strings.Contains(rc, want) {
			t.Errorf("runcmd lacks %q", want)
		}
	}
	if !strings.Contains(rc, `echo "@@GO_SHA256@@  /tmp/go@@GO_VERSION@@.linux-amd64.tar.gz" | sha256sum -c -`) {
		t.Error("go tarball not checked with sha256sum -c")
	}
	if strings.Index(rc, "/opt/bench-src/deploy/bench/install.sh") < strings.Index(rc, "git clone") {
		t.Error("install.sh runs before the clone")
	}
}

func TestUsersKeepDefault(t *testing.T) {
	_, c := readCI(t)
	if len(c.Users) == 0 || c.Users[0] != "default" {
		t.Fatalf("users must start with default so the admin user from az vm create exists: %v", c.Users)
	}
}

// Every @@NAME@@ in cloud-init.yaml has a sed rule in provision.sh, and the
// header comment lists it.
func TestPlaceholdersFilledByProvision(t *testing.T) {
	raw, _ := readCI(t)
	prov := readFile(t, "provision.sh")
	header, _, _ := strings.Cut(raw, "package_update:")
	names := regexp.MustCompile(`@@[A-Z0-9_]+@@`).FindAllString(raw, -1)
	if len(names) == 0 {
		t.Fatal("no placeholder found")
	}
	for _, n := range names {
		if !strings.Contains(prov, `"s|`+n+`|`) {
			t.Errorf("provision.sh does not fill %s", n)
		}
		if !strings.Contains(header, n) {
			t.Errorf("the header comment of cloud-init.yaml does not list %s", n)
		}
	}
}
