package switches

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
)

var errCert = errors.New("its certificate is another one than before. If you renewed it, save the access again, otherwise somebody may pretend to be this device")

// pinned accepts one certificate. These devices sign their own, so no authority
// vouches for them. With an empty want, the first one is taken.
func pinned(want string, seen *string) *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, VerifyConnection: func(c tls.ConnectionState) error {
		if len(c.PeerCertificates) == 0 {
			return errors.New("it has no certificate")
		}
		h := sha256.Sum256(c.PeerCertificates[0].Raw)
		got := hex.EncodeToString(h[:])
		if want != "" && got != want || *seen != "" && *seen != got {
			return errCert
		}
		*seen = got
		return nil
	}}
}
