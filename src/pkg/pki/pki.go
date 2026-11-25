// Package pki mints one machine's certificate authorities before the machine
// exists.
//
// This is why a rented machine never calls the hub: with the machine's k3s CAs
// generated here, the controller can sign an admin client certificate for a
// cluster that has not booted yet. The model is cluster-api-k3s's.
//
// Per machine, never shared: a fleet-wide CA would mean a certificate minted
// for one box authenticates to every box. The controller keeps only the leaf
// credential; the CA private keys end up solely on the machine.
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

// File is one piece of CA material and where it goes on the machine. Mode is
// the cloud-init `permissions` string.
type File struct {
	Path string
	Mode string
}

// Files is THE COMPLETE SET, AND IT HAS TO BE COMPLETE. k3s skips its own CA
// generation the moment it finds custom material at first server start and
// does NOT fill in what is missing, so ten of these eleven yields a server
// that starts and then fails somewhere unrelated. Add, never subtract.
var Files = []File{
	// Signs the apiserver's serving cert, which k3s still mints at boot from
	// --tls-san: generating certificates never needs the machine's address.
	{K3sTLSDir + "/server-ca.crt", "0640"},
	{K3sTLSDir + "/server-ca.key", "0600"},
	// --client-ca-file; the controller's admin cert is signed by this one.
	{K3sTLSDir + "/client-ca.crt", "0640"},
	{K3sTLSDir + "/client-ca.key", "0600"},
	// Aggregation layer. Wrong here and k3s starts Ready with only
	// APIServices and metrics broken.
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
	// Machines live hours, so rotation logic would be pure liability.
	validity = 3650 * 24 * time.Hour
	// A VM behind real time until NTP settles rejects a not-yet-valid CA at
	// k3s startup, and the error reads as a TLS fault rather than a clock one.
	backdate = 5 * time.Minute
)

// Credentials is what the controller keeps for one machine: a leaf cert, its
// key, and the CA to verify the machine with. No CA private key, by
// construction. All PEM.
//
// Not a kubeconfig: the machine's address is unknown when these are
// generated, so one is derived from these plus the address when needed.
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

// Generate returns the machine's CA material, keyed by path on the machine
// with single-line base64 values (exactly Files), and the credentials the
// controller keeps.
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
	// Signs service-account tokens rather than certificates. RSA-2048 because
	// that is what k3s generates for itself.
	serviceKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generating service account key, %w", err)
	}
	if raw["service.key"], err = pemKey(serviceKey); err != nil {
		return nil, nil, err
	}

	// Driven by Files rather than by what was generated above: a file
	// declared there and missing here must fail now, not on the machine.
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

// adminCert is the controller's credential on the machine.
//
// SIGNED BY client-ca, NOT server-ca: k3s passes client-ca.crt as the
// apiserver's --client-ca-file, and the wrong authority gives a bare 401 with
// no hint, minutes into a peering. O=system:masters grants cluster-admin
// through the built-in binding, so there is no RBAC to create on the machine.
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

// Kubeconfig for this machine at ip. The CA embedded is the SERVER CA: it is
// what the machine's serving certificate chains to. The client CA would make
// every connection fail verification.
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
