// SPDX-License-Identifier: AGPL-3.0-only

package bench

import (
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
	if !strings.Contains(c.file(t, "/etc/docker/daemon.json"), `"data-root": "/data/docker"`) {
		t.Fatal("daemon.json lacks data-root /data/docker")
	}
	for _, p := range []string{"docker.io", "docker-buildx", "docker-compose-v2", "git", "git-lfs", "jq", "curl", "iptables-persistent"} {
		ok := false
		for _, q := range c.Packages {
			ok = ok || q == p
		}
		if !ok {
			t.Errorf("package %s missing", p)
		}
	}
	for _, want := range []string{"tailscale up --authkey=@@TS_AUTHKEY@@ --hostname=vm-wus-07", "/data/runner"} {
		if !strings.Contains(raw, want) {
			t.Errorf("cloud-init.yaml lacks %q", want)
		}
	}
	rc := c.runcmd()
	for _, want := range []string{"@@RUNNER_VERSION@@", "sha256sum -c", "@@RUNNER_SHA256@@", "chown -R runner"} {
		if !strings.Contains(rc, want) {
			t.Errorf("runcmd lacks %q", want)
		}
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
		groups, _ := m["groups"].(string)
		if !strings.Contains(groups, "docker") {
			t.Errorf("user %s not in docker group: %v", name, m["groups"])
		}
	}
	if !seen["runner"] || !seen["bench"] {
		t.Fatalf("users seen: %v", seen)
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
		"git clone --depth 1 --branch @@REPO_REF@@ https://github.com/soma-intelligence/open-health-sync /opt/bench-src",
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
