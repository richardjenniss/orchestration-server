package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"regexp"
	"syscall"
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

func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
func isReadOnly(err error) bool { return errors.Is(err, syscall.EROFS) }
func isNotEmpty(err error) bool { return errors.Is(err, syscall.ENOTEMPTY) }

func x509Pair(c, k string) (tls.Certificate, error) { return tls.X509KeyPair([]byte(c), []byte(k)) }
