// Package pki mints a machine's k3s CAs before it exists, so the controller
// holds an admin certificate without the machine ever calling the hub (as in
// cluster-api-k3s). CAs are per machine; only the leaf credential is kept.
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // RFC 5280 subject key identifier, not a security use
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"
)

// K3sTLSDir is where k3s looks for its certificate authorities.
const K3sTLSDir = "/var/lib/rancher/k3s/server/tls"

// File is CA material and its path on the machine; Mode is cloud-init's
// `permissions`.
type File struct {
	Path string
	Mode string
}

// Files must be complete: k3s generates nothing once it finds custom CA
// material, and a missing file fails somewhere unrelated.
var Files = []File{
	// k3s mints the serving cert from this at boot, so no address is needed.
	{K3sTLSDir + "/server-ca.crt", "0640"},
	{K3sTLSDir + "/server-ca.key", "0600"},
	// --client-ca-file; the controller's admin cert is signed by this one.
	{K3sTLSDir + "/client-ca.crt", "0640"},
	{K3sTLSDir + "/client-ca.key", "0600"},
	// Aggregation layer; wrong, only APIServices and metrics break.
	{K3sTLSDir + "/request-header-ca.crt", "0640"},
	{K3sTLSDir + "/request-header-ca.key", "0600"},
	{K3sTLSDir + "/etcd/peer-ca.crt", "0640"},
	{K3sTLSDir + "/etcd/peer-ca.key", "0600"},
	{K3sTLSDir + "/etcd/server-ca.crt", "0640"},
	{K3sTLSDir + "/etcd/server-ca.key", "0600"},
	// Service-account signing key: a bare private key, no certificate.
	{K3sTLSDir + "/service.key", "0600"},
}

const (
	// Machines live hours; no rotation.
	validity = 3650 * 24 * time.Hour
	// Backdated for VM clocks that lag until NTP settles.
	backdate = 5 * time.Minute
)

// Credentials is what the controller keeps (PEM, no CA key). A kubeconfig is
// derived once the machine's address is known.
type Credentials struct {
	ClientCert []byte
	ClientKey  []byte
	ServerCA   []byte
}

type authority struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	pem  []byte
}

// Generate returns the machine's CA material by path, base64 (exactly Files),
// and the controller's credentials.
func Generate() (map[string]string, *Credentials, error) {
	stamp := time.Now().Unix()
	cas := map[string]*authority{}
	for file, cn := range map[string]string{
		"server-ca":         "k3s-server-ca",
		"client-ca":         "k3s-client-ca",
		"request-header-ca": "k3s-request-header-ca",
		"etcd/peer-ca":      "etcd-peer-ca",
		"etcd/server-ca":    "etcd-server-ca",
	} {
		ca, err := selfSignedCA(fmt.Sprintf("%s@%d", cn, stamp))
		if err != nil {
			return nil, nil, fmt.Errorf("generating %s, %w", cn, err)
		}
		cas[file] = ca
	}

	raw := map[string][]byte{}
	for file, ca := range cas {
		keyPEM, err := pemKey(ca.key)
		if err != nil {
			return nil, nil, err
		}
		raw[file+".crt"] = ca.pem
		raw[file+".key"] = keyPEM
	}
	// Service-account token key; RSA-2048 like k3s's own.
	serviceKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generating service account key, %w", err)
	}
	if raw["service.key"], err = pemKey(serviceKey); err != nil {
		return nil, nil, err
	}

	// Driven by Files, so a missing one fails here, not on the machine.
	files := map[string]string{}
	for _, f := range Files {
		rel := f.Path[len(K3sTLSDir)+1:]
		data, ok := raw[rel]
		if !ok {
			return nil, nil, fmt.Errorf("pki.Generate does not produce %q, which pki.Files requires", rel)
		}
		files[f.Path] = base64.StdEncoding.EncodeToString(data)
	}

	clientCert, clientKey, err := adminCert(cas["client-ca"])
	if err != nil {
		return nil, nil, fmt.Errorf("generating admin certificate, %w", err)
	}
	return files, &Credentials{ClientCert: clientCert, ClientKey: clientKey, ServerCA: cas["server-ca"].pem}, nil
}

// selfSignedCA is one CA in the shape k3s generates for itself: EC P-256.
func selfSignedCA(commonName string) (*authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	skid := sha1.Sum(pub) //nolint:gosec
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(validity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId:          skid[:],
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &authority{key: key, cert: cert, pem: pemCert(der)}, nil
}

// adminCert is the controller's credential on the machine, signed by
// client-ca (not server-ca, which gives a bare 401). O=system:masters grants
// cluster-admin.
func adminCert(ca *authority) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "external-node-autoscaler", Organization: []string{"system:masters"}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(validity),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, nil, err
	}
	if keyPEM, err = pemKey(key); err != nil {
		return nil, nil, err
	}
	return pemCert(der), keyPEM, nil
}

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 159))
}

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func pemKey(key crypto.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encoding private key, %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// Kubeconfig for the machine at ip, trusting the server CA.
func (c *Credentials) Kubeconfig(ip string) ([]byte, error) {
	b64 := base64.StdEncoding.EncodeToString
	return json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "machine",
		"clusters": []any{map[string]any{"name": "machine", "cluster": map[string]any{
			"server":                     fmt.Sprintf("https://%s:6443", ip),
			"certificate-authority-data": b64(c.ServerCA),
		}}},
		"users": []any{map[string]any{"name": "machine", "user": map[string]any{
			"client-certificate-data": b64(c.ClientCert),
			"client-key-data":         b64(c.ClientKey),
		}}},
		"contexts": []any{map[string]any{"name": "machine", "context": map[string]any{
			"cluster": "machine", "user": "machine",
		}}},
	})
}
