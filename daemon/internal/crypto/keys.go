package crypto

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"sync"
	"time"
)

var ErrIdentity = errors.New("invalid Ed25519 identity")

type Identity struct {
	key  ed25519.PrivateKey
	spki []byte
}

func NewIdentity() (*Identity, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return identity(key)
}

func identity(key ed25519.PrivateKey) (*Identity, error) {
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, err
	}
	return &Identity{key: key, spki: der}, nil
}

func (i *Identity) SPKI() []byte            { return bytes.Clone(i.spki) }
func (i *Identity) Fingerprint() string     { return SHA256(i.spki) }
func (i *Identity) Sign(data []byte) string { return Encode(ed25519.Sign(i.key, data)) }

func (i *Identity) SealPrivate(deviceID string) ([]byte, error) {
	seed := i.key.Seed()
	defer clear(seed)
	return Seal("identity/"+deviceID+"/"+i.Fingerprint(), seed)
}

func OpenIdentity(deviceID string, spki, sealed []byte) (*Identity, error) {
	seed, err := Unseal("identity/"+deviceID+"/"+SHA256(spki), sealed)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	if len(seed) != ed25519.SeedSize {
		return nil, ErrIdentity
	}
	i, err := identity(ed25519.NewKeyFromSeed(seed))
	if err != nil || !bytes.Equal(i.spki, spki) {
		return nil, ErrIdentity
	}
	return i, nil
}

func ParseIdentity(spki []byte) (ed25519.PublicKey, error) {
	key, err := x509.ParsePKIXPublicKey(spki)
	pub, ok := key.(ed25519.PublicKey)
	if err != nil || !ok {
		return nil, ErrIdentity
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil || !bytes.Equal(spki, der) {
		return nil, ErrIdentity
	}
	return pub, nil
}

func Verify(spki, data []byte, signature string) bool {
	pub, err := ParseIdentity(spki)
	sig, decodeErr := Decode(signature)
	return err == nil && decodeErr == nil && ed25519.Verify(pub, data, sig)
}

func (i *Identity) MTLSCertificate() (tls.Certificate, error) {
	return certificate(i.key, "Connect identity", 24*time.Hour)
}

// CertificateSource is safe for concurrent TLS callbacks. Publish a new leaf
// before expiry, preserving the paired key and any certificates still in use.
func (i *Identity) CertificateSource() (func() (*tls.Certificate, error), error) {
	initial, err := i.MTLSCertificate()
	if err != nil {
		return nil, err
	}
	current := &initial
	var mu sync.Mutex
	return func() (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if now.Before(current.Leaf.NotBefore) || now.Add(time.Hour).After(current.Leaf.NotAfter) {
			next, err := i.MTLSCertificate()
			if err != nil {
				return nil, err
			}
			current = &next
		}
		return current, nil
	}, nil
}

// DTLSCertificate always uses a fresh key. Its pin covers the whole DER
// certificate, unlike the long-lived SPKI pin on the LAN.
func DTLSCertificate() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	cert, err := certificate(key, "Connect DTLS", time.Hour)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, SHA256(cert.Certificate[0]), nil
}

func certificate(key crypto.Signer, name string, ttl time.Duration) (tls.Certificate, error) {
	now := time.Now()
	t := &x509.Certificate{
		Subject:   pkix.Name{CommonName: name},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(ttl),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
