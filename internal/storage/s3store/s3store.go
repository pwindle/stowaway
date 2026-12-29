// Package s3store stores objects in any S3-compatible service: Backblaze B2,
// Wasabi, Cloudflare R2, Hetzner, IDrive e2, Storj, Scaleway, AWS, MinIO, ...
//
// To work across providers it sticks to the oldest, most widely implemented
// parts of the protocol: single PUTs signed with the SHA-256 of the payload and
// carrying Content-MD5 (no streaming signatures, no trailing checksums), plain
// ranged GETs, and ListObjectsV2 with a fallback to V1. It never retries by
// itself; wrap it with storage.WithRetry.
package s3store

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"

	"stowaway/internal/storage"
)

func init() {
	storage.Register(storage.Type{
		Name:  "s3",
		Title: "S3-compatible storage",
		Help: "Backblaze B2, Wasabi, Cloudflare R2, Hetzner, IDrive e2, Storj, Scaleway, AWS, MinIO and others. " +
			"Deleting removes old versions too, if the access key may. Otherwise, on Backblaze B2, set the bucket's lifecycle " +
			"to \"Keep only the last version\", or deleted data stays billed.",
		Fields: []storage.Field{
			{Key: "endpoint", Label: "Endpoint", Help: "For example s3.us-west-004.backblazeb2.com. HTTPS unless you write http://.", Required: true},
			{Key: "region", Label: "Region", Help: "Leave empty to detect it."},
			{Key: "bucket", Label: "Bucket", Required: true},
			{Key: "prefix", Label: "Folder in the bucket", Help: "Optional."},
			{Key: "access_key", Label: "Access key ID", Secret: true, Required: true},
			{Key: "secret_key", Label: "Secret access key", Secret: true, Required: true},
			{Key: "storage_class", Label: "Storage class", Help: "Optional. Applied to backup data only, not to the index files."},
			{Key: "path_style", Label: "Path-style addressing", Help: "auto, true or false.", Default: "auto"},
			{Key: "delete_versions", Label: "Delete old versions", Help: "auto, true or false. Versioned buckets, including every Backblaze B2 bucket, keep deleted data.", Default: "auto"},
			{Key: "create_bucket", Label: "Create missing bucket", Help: "true or false.", Default: "true"},
		},
		Open: func(ctx context.Context, cfg storage.Config) (storage.Backend, error) {
			b, err := open(ctx, cfg, nil)
			if err != nil {
				return nil, err
			}
			return b, nil
		},
	})
}

const (
	maxPut = 5 << 30 // the S3 limit for a single PUT

	// defaultStall is how long a transfer may move no bytes before it is
	// abandoned. There is deliberately no limit on the total duration.
	defaultStall = 2 * time.Minute
)

type backend struct {
	client    *minio.Client
	transport *http.Transport
	bucket    string
	prefix    string // "" or ends in "/"
	class     string
	location  string
	secrets   []string
	stall     time.Duration

	deleteVersions int // versionsAuto, versionsAlways or versionsNever
	b2             bool
	mu             sync.Mutex
	purge          *bool // in auto mode, once known
}

// open builds a backend and checks access. tune, if not nil, may adjust the
// HTTP transport; tests use it.
func open(ctx context.Context, cfg storage.Config, tune func(*http.Transport)) (*backend, error) {
	get := func(k string) string { return strings.TrimSpace(cfg.Get(k)) }
	bad := func(format string, args ...any) error {
		return storage.Permanent(fmt.Errorf("s3: "+format, args...))
	}

	host, secure, err := parseEndpoint(get("endpoint"))
	if err != nil {
		return nil, bad("%w", err)
	}
	bucket := get("bucket")
	if err := s3utils.CheckValidBucketName(bucket); err != nil {
		return nil, bad("bad bucket name: %w", err)
	}
	accessKey, secretKey := get("access_key"), get("secret_key")
	if accessKey == "" || secretKey == "" {
		return nil, bad("an access key and a secret key are both required")
	}
	prefix := strings.Trim(get("prefix"), "/")
	if prefix != "" {
		for _, seg := range strings.Split(prefix, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\r\n\x00") {
				return nil, bad("bad folder name %q", prefix)
			}
		}
		prefix += "/"
	}
	lookup := minio.BucketLookupAuto
	switch strings.ToLower(get("path_style")) {
	case "", "auto":
	case "true":
		lookup = minio.BucketLookupPath
	case "false":
		lookup = minio.BucketLookupDNS
	default:
		return nil, bad("path_style must be auto, true or false")
	}
	create := true
	switch strings.ToLower(get("create_bucket")) {
	case "", "true":
	case "false":
		create = false
	default:
		return nil, bad("create_bucket must be true or false")
	}
	versions := versionsAuto
	switch strings.ToLower(get("delete_versions")) {
	case "", "auto":
	case "true":
		versions = versionsAlways
	case "false":
		versions = versionsNever
	default:
		return nil, bad("delete_versions must be auto, true or false")
	}
	region := get("region")
	if region == "" {
		region = regionFromHost(host)
	}

	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	// HTTP/1.1 on purpose: parallel transfers get a connection each.
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           idleDialer(dialer, netStall),
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: defaultStall,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       60 * time.Second,
		DisableCompression:    true,
	}
	if tune != nil {
		tune(transport)
	}
	client, err := minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure:       secure,
		Region:       region,
		BucketLookup: lookup,
		Transport:    checked{transport},
		MaxRetries:   1, // storage.WithRetry does the retrying
	})
	if err != nil {
		return nil, bad("cannot use endpoint %q: %w", host, err)
	}

	scheme := "https://"
	if !secure {
		scheme = "http://"
	}
	b := &backend{
		deleteVersions: versions,
		b2:             isB2(host),

		client:    client,
		transport: transport,
		bucket:    bucket,
		prefix:    prefix,
		class:     get("storage_class"),
		location:  fmt.Sprintf("s3://%s/%s (%s%s)", bucket, strings.TrimSuffix(prefix, "/"), scheme, host),
		secrets:   []string{secretKey, accessKey},
		stall:     defaultStall,
	}
	if expect, _ := strconv.ParseBool(get("expect_existing")); expect {
		create = false
	}
	if err := b.check(ctx, region, create); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

// check verifies the credentials and bucket with a one-key listing, which
// works for keys restricted to a single bucket (they often may not HEAD it).
func (b *backend) check(ctx context.Context, region string, create bool) error {
	stop := errors.New("stop")
	err := b.list(ctx, "", 1, func(storage.Info) error { return stop })
	if err == nil || errors.Is(err, stop) {
		return nil
	}
	if minio.ToErrorResponse(err).Code != minio.NoSuchBucket || !create {
		return b.fail(ctx, "open", "", err)
	}
	err = b.client.MakeBucket(ctx, b.bucket, minio.MakeBucketOptions{Region: region})
	if err != nil && minio.ToErrorResponse(err).Code != minio.BucketAlreadyOwnedByYou {
		return b.fail(ctx, "create bucket", "", err)
	}
	return nil
}

func parseEndpoint(s string) (host string, secure bool, err error) {
	if s == "" {
		return "", false, errors.New("an endpoint is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	// The input is never echoed: someone may have pasted credentials into it.
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false, errors.New("the endpoint must look like s3.example.com or http://host:port, without a path or credentials")
	}
	return u.Host, u.Scheme == "https", nil
}

// regionFromHost knows the naming schemes of some providers, which saves a
// lookup request. An empty result lets the client ask the server.
func regionFromHost(host string) string {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
		return "auto"
	}
	if host == "s3.wasabisys.com" {
		return "us-east-1"
	}
	for _, domain := range []string{".backblazeb2.com", ".wasabisys.com", ".scw.cloud"} {
		if rest, ok := strings.CutSuffix(host, domain); ok {
			if region, ok := strings.CutPrefix(rest, "s3."); ok && !strings.Contains(region, ".") {
				return region
			}
		}
	}
	return ""
}

func (b *backend) Location() string { return b.location }

func (b *backend) Close() error {
	b.transport.CloseIdleConnections()
	return nil
}
