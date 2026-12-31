package server

import (
	"context"
	"crypto/tls"
	"net/http"
	"regexp"
)

var (
	tokenRE     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	storageIDRE = regexp.MustCompile(`^s[0-9a-f]{8}$`)
	answerIDRE  = regexp.MustCompile(`^a[0-9a-f]{8}$`)
	netDevIDRE  = regexp.MustCompile(`^n[0-9a-f]{8}$`)
	partUUIDRE  = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	biosDriveRE = regexp.MustCompile(`^0x8[0-9a-f]$`)
)

func contextWithLocal(r *http.Request) context.Context {
	return context.WithValue(r.Context(), localKey{}, true)
}

func x509Pair(c, k string) (tls.Certificate, error) { return tls.X509KeyPair([]byte(c), []byte(k)) }
