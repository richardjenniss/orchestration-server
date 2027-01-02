package svc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"time"
)

// Pair is a certificate and its key in PEM format.
type Pair struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// Phones and browsers refuse certificates that are valid for more than 825 days.
const certLife = 820 * 24 * time.Hour

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}

func encode(der []byte, key *ecdsa.PrivateKey) (Pair, error) {
	k, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Pair{}, err
	}
	return Pair{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))}, nil
}

// NewCA makes the authority that signs the certificates of all services.
func NewCA() (Pair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Pair{}, err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "Orchestration Server services", Organization: []string{"Orchestration Server"}},
		// The server may have no correct clock, so the range is wide.
		NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2060, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return Pair{}, err
	}
	return encode(der, key)
}

// Issue makes a certificate for a service with these names and its address.
func (ca Pair) Issue(now time.Time, address string, names ...string) (Pair, error) {
	c, err := tls.X509KeyPair([]byte(ca.Cert), []byte(ca.Key))
	if err != nil {
		return Pair{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Pair{}, err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, IPAddresses: []net.IP{net.ParseIP(address)},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(certLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, t, c.Leaf, &key.PublicKey, c.PrivateKey)
	if err != nil {
		return Pair{}, err
	}
	return encode(der, key)
}

// Ends is when the certificate runs out.
func (p Pair) Ends() time.Time {
	if b, _ := pem.Decode([]byte(p.Cert)); b != nil {
		if c, err := x509.ParseCertificate(b.Bytes); err == nil {
			return c.NotAfter
		}
	}
	return time.Time{}
}

// Check looks at a certificate that somebody brings along.
func (p Pair) Check(now time.Time, name string) error {
	c, err := tls.X509KeyPair([]byte(p.Cert), []byte(p.Key))
	if err != nil {
		return errors.New("the certificate and the key don't belong together, or they are not in PEM format. A key with a password does not work")
	}
	if err := c.Leaf.VerifyHostname(name); err != nil {
		return errors.New("the certificate is not for " + name)
	}
	if now.After(c.Leaf.NotAfter) {
		return errors.New("the certificate has expired")
	}
	return nil
}
