package bootstrap

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/haptikos/external-node-autoscaler/src/pkg/pki"
)

var machinePKI = func() map[string]string {
	files, _, err := pki.Generate()
	if err != nil {
		panic(err)
	}
	return files
}()

func machine() Machine {
	return Machine{
		Name: "cpu-dryrun-abc12", PKI: machinePKI, LiqoVersion: "v1.2.0",
		HubEgressIPs: []string{"203.0.113.10", "203.0.113.11"},
		GPU:          true, Provider: "vultr", Pool: "cpu-dryrun",
	}
}

type parsed struct {
	WriteFiles []struct {
		Path        string `yaml:"path"`
		Encoding    string `yaml:"encoding"`
		Content     string `yaml:"content"`
		Owner       string `yaml:"owner"`
		Permissions string `yaml:"permissions"`
	} `yaml:"write_files"`
	RunCmd            []any `yaml:"runcmd"`
	SSHAuthorizedKeys any   `yaml:"ssh_authorized_keys"`
}

func build(t *testing.T, m Machine) (string, parsed) {
	t.Helper()
	raw, err := CloudConfig(m)
	if err != nil {
		t.Fatal(err)
	}
	var doc parsed
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("output is not YAML: %v", err)
	}
	return raw, doc
}

func content(t *testing.T, doc parsed, path string) (string, string) {
	t.Helper()
	for _, w := range doc.WriteFiles {
		if w.Path == path {
			return w.Content, w.Permissions
		}
	}
	t.Fatalf("no write_files entry for %s", path)
	return "", ""
}

// Hetzner refuses user_data over 32 KiB, the smallest limit of any provider.
// A machine with SSH keys and every option set is the largest document.
func TestTheDocumentFitsTheSmallestUserDataLimit(t *testing.T) {
	const limit = 32 * 1024
	m := machine()
	m.SSHPublicKeys = []string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C7okWi0dh2l9GKJl one@example",
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C7okWi0dh2l9GKJl two@example",
	}
	m.SSHAllowedFrom = []string{"198.51.100.0/24"}
	raw, _ := build(t, m)
	if len(raw) > limit {
		t.Errorf("the cloud-config is %d bytes; Hetzner accepts at most %d", len(raw), limit)
	}
}

func TestItStartsWithTheCloudConfigMarker(t *testing.T) {
	raw, _ := build(t, machine())
	if !strings.HasPrefix(raw, "#cloud-config\n") {
		t.Errorf("cloud-init ignores a document that does not start with the marker; got %q", raw[:20])
	}
}

// A `: ` inside an entry would turn it into a mapping and cloud-init refuses
// the whole module.
func TestRuncmdEntriesAreStrings(t *testing.T) {
	_, doc := build(t, machine())
	if len(doc.RunCmd) != 1 || doc.RunCmd[0] != ScriptPath {
		t.Errorf("runcmd = %v", doc.RunCmd)
	}
}

func TestEmptySSHKeysOmitTheKeyEntirely(t *testing.T) {
	m := machine()
	m.SSHPublicKeys = []string{"  ", ""}
	raw, _ := build(t, m)
	if strings.Contains(raw, "ssh_authorized_keys") {
		t.Error("an empty ssh_authorized_keys parses as null and invalidates the document")
	}
}

func TestSSHKeysAreAListWhenPresent(t *testing.T) {
	m := machine()
	m.SSHPublicKeys = []string{"ssh-ed25519 AAAA a@b ", ""}
	_, doc := build(t, m)
	keys, ok := doc.SSHAuthorizedKeys.([]any)
	if !ok || len(keys) != 1 || keys[0] != "ssh-ed25519 AAAA a@b" {
		t.Errorf("ssh_authorized_keys = %#v", doc.SSHAuthorizedKeys)
	}
}

// Never templated, so the file in the repo is exactly what runs on the
// machine and `bash -n` on it means something.
func TestTheScriptIsShippedByteForByte(t *testing.T) {
	_, doc := build(t, machine())
	shipped, mode := content(t, doc, ScriptPath)
	if shipped != Script {
		t.Error("the script on the machine differs from provision.sh")
	}
	if mode != "0700" {
		t.Errorf("permissions = %q", mode)
	}
}

// Silent-degradation guard: an encoder that falls back to an escaped scalar
// still boots, but the script is unreadable in `cloud-init query userdata`
// when someone is working out why a machine failed.
func TestTheScriptIsEmittedAsAReadableBlock(t *testing.T) {
	raw, _ := build(t, machine())
	i := strings.Index(raw, "path: "+ScriptPath)
	if i < 0 || !strings.Contains(raw[i:i+200], "content: |") {
		t.Error("provision.sh is not a literal block")
	}
}

// A machine is on the public internet, and an image can ship with password
// login on. SSH is opened only when there is a key to log in with.
func TestSSHIsClosedUnlessThereAreKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		keys, from []string
		want       string
	}{
		"no keys":             {nil, nil, "SSH_ALLOW_FROM=''"},
		"no keys, sources":    {[]string{" "}, []string{"203.0.113.7"}, "SSH_ALLOW_FROM=''"},
		"keys":                {[]string{"ssh-ed25519 AAAA a@b"}, nil, "SSH_ALLOW_FROM=any"},
		"keys from somewhere": {[]string{"ssh-ed25519 AAAA a@b"}, []string{"203.0.113.7", "198.51.100.0/24"}, "SSH_ALLOW_FROM='203.0.113.7 198.51.100.0/24'"},
	} {
		m := machine()
		m.SSHPublicKeys, m.SSHAllowedFrom = tc.keys, tc.from
		_, doc := build(t, m)
		if env, _ := content(t, doc, EnvPath); !strings.Contains(env, tc.want+"\n") {
			t.Errorf("%s: env = %q, want %s", name, env, tc.want)
		}
	}
}

// Everything downloaded at boot is fetched by version and checked.
func TestNothingIsInstalledFromAnUnpinnedURL(t *testing.T) {
	// Comments aside: they explain what is NOT done.
	var code []string
	for _, line := range strings.Split(Script, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			code = append(code, line)
		}
	}
	piped := regexp.MustCompile(`get\.k3s\.io|INSTALL_K3S_CHANNEL|\|\s*(sh|bash|tar)\b`)
	if found := piped.FindString(strings.Join(code, "\n")); found != "" {
		t.Errorf("provision.sh contains %q: an unchecked download run as root", found)
	}
	// The firewall comes up before anything is installed.
	firewall, k3s := strings.Index(Script, "ufw --force enable"), strings.Index(Script, "k3s-install.sh server")
	if firewall < 0 || k3s < 0 || firewall > k3s {
		t.Error("the firewall is not enabled before k3s is installed")
	}
}

func TestTheEnvFileCarriesWhatTheScriptSources(t *testing.T) {
	m := machine()
	m.GPU = false
	_, doc := build(t, m)
	env, mode := content(t, doc, EnvPath)
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(env), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	if len(got) != 5 || got["NAME"] != "cpu-dryrun-abc12" || got["GPU"] != "false" || got["LIQO_VERSION"] != "v1.2.0" {
		t.Errorf("env = %v", got)
	}
	if mode != "0600" {
		t.Errorf("permissions = %q", mode)
	}
	// An env file is executed by the shell that sources it.
	if !strings.Contains(env, "HUB_EGRESS_IPS='203.0.113.10 203.0.113.11'") {
		t.Errorf("address list is not shell-quoted: %q", env)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":          "''",
		"v1.2.0":    "v1.2.0",
		"a b":       "'a b'",
		"it's":      `'it'"'"'s'`,
		"$(reboot)": "'$(reboot)'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestTheGPUFlagReachesTheNodeLabels(t *testing.T) {
	for _, gpu := range []bool{true, false} {
		m := machine()
		m.GPU = gpu
		_, doc := build(t, m)
		raw, _ := content(t, doc, "/etc/rancher/k3s/config.yaml")
		var cfg struct {
			NodeName  string   `yaml:"node-name"`
			NodeLabel []string `yaml:"node-label"`
		}
		if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		want := "byon/gpu=false"
		if gpu {
			want = "byon/gpu=true"
		}
		if !strings.Contains(strings.Join(cfg.NodeLabel, " "), want) {
			t.Errorf("gpu=%v: labels = %v", gpu, cfg.NodeLabel)
		}
		// The name is applied verbatim: it is the Liqo cluster id, and a
		// renamed node breaks every teardown path.
		if cfg.NodeName != "cpu-dryrun-abc12" {
			t.Errorf("node-name = %q", cfg.NodeName)
		}
	}
}

func TestEveryDeclaredCAFileIsWritten(t *testing.T) {
	_, doc := build(t, machine())
	for _, f := range pki.Files {
		found := false
		for _, w := range doc.WriteFiles {
			if w.Path != f.Path {
				continue
			}
			found = true
			if w.Permissions != f.Mode || w.Owner != "root:root" || w.Encoding != "b64" {
				t.Errorf("%s: mode=%s owner=%s encoding=%s", f.Path, w.Permissions, w.Owner, w.Encoding)
			}
			if _, err := base64.StdEncoding.DecodeString(w.Content); err != nil {
				t.Errorf("%s: content is not base64", f.Path)
			}
			if strings.HasSuffix(f.Path, ".key") && w.Permissions != "0600" {
				t.Errorf("%s: a private key is readable by more than root", f.Path)
			}
		}
		if !found {
			t.Errorf("%s is not written", f.Path)
		}
	}
}

func TestAnIncompleteCASetIsRefused(t *testing.T) {
	m := machine()
	m.PKI = map[string]string{pki.Files[0].Path: "eA=="}
	if _, err := CloudConfig(m); err == nil {
		t.Error("k3s does not fill in a partial CA set; this must not render")
	}
}
