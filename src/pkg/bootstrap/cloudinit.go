// Package bootstrap builds a machine's cloud-init user data. The document is
// serialised by a YAML library, never templated as text. Machine-specific
// values go into an env file, so provision.sh is identical everywhere.
package bootstrap

import (
	_ "embed"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/haptikos/external-node-autoscaler/src/pkg/pki"
)

// Script is what every machine runs, byte for byte.
//
//go:embed provision.sh
var Script string

const (
	ScriptPath = "/root/provision.sh"
	EnvPath    = "/root/provision.env"
)

// Machine is everything one machine needs to stand itself up.
type Machine struct {
	// Name is the k3s node name, Liqo cluster id and virtual node name.
	Name string
	// PKI maps path on the machine to single-line base64, exactly pki.Files.
	PKI         map[string]string
	LiqoVersion string
	// HubEgressIPs, if set, are the only sources admitted to k3s and WireGuard.
	HubEgressIPs []string
	// SSH is open only with keys; SSHAllowedFrom narrows it (empty: anyone).
	SSHPublicKeys  []string
	SSHAllowedFrom []string
	// GPU installs the NVIDIA stack and waits for an allocatable GPU.
	GPU bool
	// Provider and Pool are informational labels on the machine's own node.
	Provider string
	Pool     string
}

// block is emitted as a YAML literal block, for readability.
type block string

func (b block) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.LiteralStyle, Value: string(b)}, nil
}

type writeFile struct {
	Path        string `yaml:"path"`
	Encoding    string `yaml:"encoding,omitempty"`
	Content     any    `yaml:"content"`
	Owner       string `yaml:"owner,omitempty"`
	Permissions string `yaml:"permissions,omitempty"`
}

type cloudConfig struct {
	PackageUpdate bool        `yaml:"package_update"`
	WriteFiles    []writeFile `yaml:"write_files"`
	RunCmd        []string    `yaml:"runcmd"`
	// omitempty matters: an empty list parses as null and is rejected.
	SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys,omitempty"`
}

// CloudConfig returns the complete #cloud-config document for one machine.
func CloudConfig(m Machine) (string, error) {
	// write_files runs before runcmd, so the CAs exist before k3s starts.
	var files []writeFile
	for _, f := range pki.Files {
		content, ok := m.PKI[f.Path]
		if !ok {
			return "", fmt.Errorf("pki is missing %s; k3s does not fill in a partial CA set", f.Path)
		}
		files = append(files, writeFile{Path: f.Path, Encoding: "b64", Content: content, Owner: "root:root", Permissions: f.Mode})
	}

	k3s, err := k3sConfig(m)
	if err != nil {
		return "", err
	}
	var keys []string
	for _, key := range m.SSHPublicKeys {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	sshFrom := ""
	if len(keys) > 0 {
		sshFrom = "any"
		if len(m.SSHAllowedFrom) > 0 {
			sshFrom = strings.Join(m.SSHAllowedFrom, " ")
		}
	}
	files = append(files,
		writeFile{Path: "/etc/rancher/k3s/config.yaml", Content: block(k3s)},
		writeFile{Path: EnvPath, Owner: "root:root", Permissions: "0600", Content: block(envFile(map[string]string{
			"NAME":           m.Name,
			"GPU":            strconv.FormatBool(m.GPU),
			"LIQO_VERSION":   m.LiqoVersion,
			"HUB_EGRESS_IPS": strings.Join(m.HubEgressIPs, " "),
			"SSH_ALLOW_FROM": sshFrom,
		}))},
		writeFile{Path: ScriptPath, Owner: "root:root", Permissions: "0700", Content: block(Script)},
	)

	doc := cloudConfig{PackageUpdate: true, WriteFiles: files, RunCmd: []string{ScriptPath}, SSHAuthorizedKeys: keys}

	body, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("serialising cloud-config, %w", err)
	}
	return "#cloud-config\n" + string(body), nil
}

// k3sConfig is /etc/rancher/k3s/config.yaml.
func k3sConfig(m Machine) (string, error) {
	labels := []string{
		"external-node-autoscaler/managed=true",
		"byon/hoster=" + m.Provider,
		"byon/gpu=" + strconv.FormatBool(m.GPU),
	}
	if m.Pool != "" {
		labels = append(labels, "byon/pool="+m.Pool)
	}
	out, err := yaml.Marshal(struct {
		NodeName  string   `yaml:"node-name"`
		NodeLabel []string `yaml:"node-label"`
		Disable   []string `yaml:"disable"`
	}{
		NodeName:  m.Name,
		NodeLabel: labels,
		// Traffic arrives through the Liqo tunnel.
		Disable: []string{"traefik", "servicelb"},
	})
	if err != nil {
		return "", fmt.Errorf("serialising k3s config, %w", err)
	}
	return string(out), nil
}

// envFile renders shell-quoted `KEY=value` lines for provision.sh.
func envFile(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, shellQuote(values[k]))
	}
	return b.String()
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// shellQuote works like Python's shlex.quote.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
