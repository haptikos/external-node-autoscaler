package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

// Generated once: keygen is the slowest thing in this package.
var files, creds = func() (map[string]string, *Credentials) {
	f, c, err := Generate()
	if err != nil {
		panic(err)
	}
	return f, c
}()

func decode(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(files[K3sTLSDir+"/"+rel])
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return data
}

func parseCert(t *testing.T, pemBytes []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func parseKey(t *testing.T, pemBytes []byte) any {
	t.Helper()
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// The all-or-none constraint: k3s bypasses CA generation on finding custom
// material and does not fill in what is missing.
func TestGeneratesExactlyTheDeclaredFileSet(t *testing.T) {
	if len(files) != 11 || len(Files) != 11 {
		t.Fatalf("generated %d files for %d declared, want 11 and 11", len(files), len(Files))
	}
	for _, f := range Files {
		if _, ok := files[f.Path]; !ok {
			t.Errorf("%s declared but not generated", f.Path)
		}
	}
}

func TestEveryValueIsSingleLineBase64PEM(t *testing.T) {
	for path, value := range files {
		if strings.Contains(value, "\n") {
			t.Errorf("%s: value has a line break", path)
		}
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil || !bytes.HasPrefix(data, []byte("-----BEGIN")) {
			t.Errorf("%s: not base64 of a PEM block", path)
		}
	}
}

func TestCACertsAreSelfSignedAuthorities(t *testing.T) {
	for _, f := range Files {
		if !strings.HasSuffix(f.Path, ".crt") {
			continue
		}
		rel := f.Path[len(K3sTLSDir)+1:]
		cert := parseCert(t, decode(t, rel))
		if !cert.IsCA || !cert.BasicConstraintsValid {
			t.Errorf("%s: not a CA", rel)
		}
		if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			t.Errorf("%s: cannot sign certificates", rel)
		}
		if err := cert.CheckSignatureFrom(cert); err != nil {
			t.Errorf("%s: not self-signed: %v", rel, err)
		}
	}
}

func TestCAKeysAreECP256LikeK3sGenerates(t *testing.T) {
	for _, f := range Files {
		if !strings.HasSuffix(f.Path, "-ca.key") {
			continue
		}
		rel := f.Path[len(K3sTLSDir)+1:]
		key, ok := parseKey(t, decode(t, rel)).(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() {
			t.Errorf("%s: not an EC P-256 key", rel)
		}
	}
}

// RSA-2048 while every CA is EC, matching k3s.
func TestServiceKeyIsRSA2048(t *testing.T) {
	key, ok := parseKey(t, decode(t, "service.key")).(*rsa.PrivateKey)
	if !ok || key.N.BitLen() != 2048 {
		t.Errorf("service.key is not RSA-2048")
	}
}

// The most consequential wiring mistake available here: k3s passes
// client-ca.crt as --client-ca-file, so a cert signed by server-ca returns a
// bare 401 with no hint, ten minutes into a peering.
func TestAdminCertIsSignedByClientCANotServerCA(t *testing.T) {
	admin := parseCert(t, creds.ClientCert)
	if err := admin.CheckSignatureFrom(parseCert(t, decode(t, "client-ca.crt"))); err != nil {
		t.Errorf("not signed by client-ca: %v", err)
	}
	if err := admin.CheckSignatureFrom(parseCert(t, decode(t, "server-ca.crt"))); err == nil {
		t.Error("verifies against server-ca, which k3s does not use for client auth")
	}
}

// The whole authorization story on the machine; there is no RBAC to create.
func TestAdminCertCarriesSystemMasters(t *testing.T) {
	admin := parseCert(t, creds.ClientCert)
	if len(admin.Subject.Organization) != 1 || admin.Subject.Organization[0] != "system:masters" {
		t.Errorf("organization = %v", admin.Subject.Organization)
	}
	if len(admin.ExtKeyUsage) != 1 || admin.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Errorf("ext key usage = %v, want client auth", admin.ExtKeyUsage)
	}
	if admin.IsCA {
		t.Error("the admin cert is a CA")
	}
}

func TestCertsAreBackdatedAgainstASlowNTPSettle(t *testing.T) {
	now := time.Now()
	for name, cert := range map[string]*x509.Certificate{
		"admin":     parseCert(t, creds.ClientCert),
		"server-ca": parseCert(t, decode(t, "server-ca.crt")),
	} {
		if !cert.NotBefore.Before(now.Add(-time.Minute)) {
			t.Errorf("%s: not backdated", name)
		}
		if !cert.NotAfter.After(now.Add(365 * 24 * time.Hour)) {
			t.Errorf("%s: expires within a year", name)
		}
	}
}

// A leaked hub Secret yields admin on one ephemeral machine, not the
// authority to mint credentials for it.
func TestTheControllerKeepsNoCAPrivateKey(t *testing.T) {
	kept := bytes.Join([][]byte{creds.ClientCert, creds.ClientKey, creds.ServerCA}, nil)
	for _, f := range Files {
		if !strings.HasSuffix(f.Path, ".key") {
			continue
		}
		rel := f.Path[len(K3sTLSDir)+1:]
		if bytes.Contains(kept, decode(t, rel)) {
			t.Errorf("credentials contain %s", rel)
		}
	}
}

// A shared CA would let a cert minted for one box authenticate to every box.
func TestEachMachineGetsItsOwnAuthorities(t *testing.T) {
	other, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	for path := range files {
		if files[path] == other[path] {
			t.Errorf("%s is identical across two machines", path)
		}
	}
}

// The other easy transposition: client-ca here fails the handshake.
func TestKubeconfigEmbedsServerCANotClientCA(t *testing.T) {
	raw, err := creds.Kubeconfig("203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Clusters []struct {
			Cluster map[string]string `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			User map[string]string `json:"user"`
		} `json:"users"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cluster := cfg.Clusters[0].Cluster
	if cluster["server"] != "https://203.0.113.7:6443" {
		t.Errorf("server = %q", cluster["server"])
	}
	ca, _ := base64.StdEncoding.DecodeString(cluster["certificate-authority-data"])
	if !bytes.Equal(ca, decode(t, "server-ca.crt")) {
		t.Error("certificate-authority-data is not the server CA")
	}
	if _, ok := cluster["insecure-skip-tls-verify"]; ok {
		t.Error("kubeconfig skips TLS verification")
	}
	cert, _ := base64.StdEncoding.DecodeString(cfg.Users[0].User["client-certificate-data"])
	key, _ := base64.StdEncoding.DecodeString(cfg.Users[0].User["client-key-data"])
	if !bytes.Equal(cert, creds.ClientCert) || !bytes.Equal(key, creds.ClientKey) {
		t.Error("user credentials are not the admin cert and key")
	}
}
