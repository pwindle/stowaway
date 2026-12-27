package s3store

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/minio/minio-go/v7"

	"stowaway/internal/storage"
)

// opError carries a message that has been cleaned of credentials. It wraps
// only sentinels, so the original error text cannot resurface.
type opError struct {
	msg  string
	kind error // storage.ErrNotExist, storage.ErrPermanent, or nil: retry
}

func (e *opError) Error() string { return e.msg }
func (e *opError) Unwrap() error { return e.kind }

// fail turns an error from the client into what storage.Backend promises.
func (b *backend) fail(ctx context.Context, op, key string, err error) error {
	what := "s3: " + op
	if key != "" {
		what += " " + key
	}
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("%s: %w", what, cerr)
	}
	msg, kind := classify(err)
	msg = what + ": " + msg
	for _, s := range b.secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	return &opError{msg, kind}
}

func classify(err error) (string, error) {
	var e minio.ErrorResponse
	if !errors.As(err, &e) {
		var (
			authority x509.UnknownAuthorityError
			hostname  x509.HostnameError
			invalid   x509.CertificateInvalidError
			verify    *tls.CertificateVerificationError
		)
		if errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &verify) {
			return "the server's TLS certificate is not trusted; check the endpoint: " + err.Error(), storage.ErrPermanent
		}
		return err.Error(), nil // network trouble
	}

	detail := e.Code
	if e.Message != "" && e.Message != e.Code {
		detail += ": " + e.Message
	}
	if e.StatusCode != 0 {
		detail += fmt.Sprintf(" (HTTP %d)", e.StatusCode)
	}
	permanent := func(sentence string) (string, error) {
		return sentence + " [" + detail + "]", storage.ErrPermanent
	}
	lower := strings.ToLower(e.Code + " " + e.Message)

	switch e.Code {
	case "NoSuchKey", "NoSuchVersion", "NotFound":
		return detail, storage.ErrNotExist
	case "NoSuchBucket":
		return permanent("The bucket does not exist. Check its name and the endpoint.")
	case "RequestTimeTooSkewed":
		return permanent("This computer's clock is wrong. Set the date and time correctly, then try again.")
	case "BadDigest", "XAmzContentSHA256Mismatch", "InvalidDigest", "IncompleteBody",
		"RequestTimeout", "SlowDown", "OperationAborted", "InternalError", "ServiceUnavailable":
		return detail, nil
	}
	// Providers report spending caps and quotas in many ways.
	if strings.Contains(lower, "cap exceeded") || strings.Contains(lower, "quota") ||
		strings.Contains(lower, "storage limit") || e.Code == "XMinioStorageFull" ||
		e.StatusCode == http.StatusInsufficientStorage || e.StatusCode == http.StatusPaymentRequired {
		if e.StatusCode != http.StatusTooManyRequests && e.Code != "SlowDown" {
			return permanent("A storage quota or spending cap is exhausted. Raise it in your provider's account settings.")
		}
	}
	switch e.Code {
	case "InvalidAccessKeyId":
		return permanent("The provider does not know this access key ID. Check it, and that it belongs to this endpoint.")
	case "SignatureDoesNotMatch":
		return permanent("The provider rejected the signature. Check the secret access key and the region.")
	case "AccessDenied", "AllAccessDisabled", "AccountProblem", "InvalidToken", "ExpiredToken":
		return permanent("Access denied. Check that the access key may read, write, list and delete in this bucket.")
	case "AuthorizationHeaderMalformed", "InvalidRegion", "PermanentRedirect", "TemporaryRedirect":
		hint := "Wrong region or endpoint."
		if e.Region != "" {
			hint = fmt.Sprintf("Wrong region or endpoint: the bucket is in region %q.", e.Region)
		}
		return permanent(hint)
	case "BucketAlreadyExists":
		return permanent("Someone else already uses this bucket name. Choose another.")
	case "InvalidStorageClass":
		return permanent("The provider does not support this storage class.")
	}
	switch s := e.StatusCode; {
	case s == http.StatusRequestTimeout || s == http.StatusConflict || s == http.StatusTooManyRequests:
		return detail, nil
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		return permanent("Access denied.")
	case s >= 300 && s < 500 && s != http.StatusRequestedRangeNotSatisfiable:
		return permanent("The provider rejected the request.")
	}
	return detail, nil
}
