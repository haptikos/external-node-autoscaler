// Package bootstrap builds the cloud-init user data a rented machine boots
// with. Shared by every provider that rents a raw VM.
//
// ASSEMBLED, NOT CONCATENATED. The document is built as values and serialised
// by a YAML library, which is the whole design. YAML written by string
// substitution fails in ways a YAML check cannot catch: a `: ` inside a runcmd
// entry becomes a mapping and cloud-init refuses the whole module; a
// multi-line value at the wrong indentation truncates everything after it; an
// empty ssh key list renders as null and invalidates the document.
//
// The machine-specific inputs go into one env file that provision.sh sources,
// so the script itself is identical on every machine and can be linted,
// diffed and run by hand.
package bootstrap

import (
	_ "embed"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
)

// Script is what every machine runs, byte for byte. A real script with no
// placeholders in it: `bash -n` and shellcheck read it directly.
//
//go:embed provision.sh
var Script string

const (
	ScriptPath = "/root/provision.sh"
	EnvPath    = "/root/provision.env"
)

// Machine is everything one machine needs to stand itself up.
type Machine struct {
	// Name is the machine's identity everywhere: k3s node name, Liqo cluster
	// id, tenant namespace suffix, virtual node name.
	Name string
	// PKI maps path on the machine to single-line base64, exactly pki.Files.
	PKI         map[string]string
	LiqoVersion string
	// HubEgressIPs are the only sources the machine's firewall admits to the
	// k3s API and the WireGuard ports. Empty admits any source.
	HubEgressIPs []string
	// SSHPublicKeys open SSH on the machine's firewall; with none it stays
	// closed. SSHAllowedFrom narrows who may connect; empty is anyone.
	SSHPublicKeys  []string
	SSHAllowedFrom []string
	// GPU installs the NVIDIA stack and holds the node back until a GPU is
	// allocatable.
	GPU bool
	// Provider and Pool only become labels on the machine's own k3s node,
	// which the hub never schedules against. Nothing selects on them.
	Provider string
	Pool     string
}

// block is a string the YAML encoder must emit as a literal block, so a
// script or a config file stays readable in `cloud-init query userdata`.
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
	// omitempty is load-bearing: `ssh_authorized_keys:` with nothing under it
	// parses as null and cloud-init rejects the whole document.
	SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys,omitempty"`
}

// CloudConfig returns the complete #cloud-config document for one machine.
func CloudConfig(m Machine) (string, error) {
	// write_files runs before runcmd, which is what satisfies k3s's "CAs in
	// place before first server start" requirement structurally rather than
	// by ordering care inside a script.
	var files []writeFile
	for _, f := range pki.Files {
		content, ok := m.PKI[f.Path]
		if !ok {
			return "", fmt.Errorf("pki is missing %s; k3s does not fill in a partial CA set", f.Path)
		}
		// b64 because the values already are, and because a certificate is
		// not something to read in a user-data dump.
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
	// What the firewall does about SSH: nothing allowed without a key to log
	// in with, the listed sources when there are some, otherwise anyone.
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

// k3sConfig is /etc/rancher/k3s/config.yaml, itself serialised rather than
// written out.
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
		// Nothing here serves ingress. Traffic arrives through the Liqo
		// tunnel, never from this box's own network.
		Disable: []string{"traefik", "servicelb"},
	})
	if err != nil {
		return "", fmt.Errorf("serialising k3s config, %w", err)
	}
	return string(out), nil
}

// envFile renders `KEY=value` lines for provision.sh to source. Quoted: an
// env file is executed by the shell that reads it.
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

// shellQuote is Python's shlex.quote: bare when nothing needs quoting,
// otherwise single quotes with embedded single quotes closed and reopened.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
