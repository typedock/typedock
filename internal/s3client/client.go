package s3client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	// DefaultMultipartThreshold switches PutFile to S3 multipart uploads above 32 MiB.
	DefaultMultipartThreshold int64 = 32 << 20
	// DefaultMultipartPartSize is the chunk size per multipart part (8 MiB, >= S3 5 MiB minimum).
	DefaultMultipartPartSize int64 = 8 << 20
)

// Config holds S3 / Cloudflare R2 / MinIO / GCS XML API connection settings.
type Config struct {
	Endpoint     string
	Region       string
	Bucket       string
	AccessKey    string
	SecretKey    string
	SessionToken string
	PublicURL    string
	Prefix       string
	PathStyle    bool
	AuthMode     string // "sigv4" (default), "gcp-metadata", "aws-ecs"
}

// IsConfigured reports whether minimum credentials and bucket info are present.
func (c Config) IsConfigured() bool {
	if strings.TrimSpace(c.Endpoint) == "" || strings.TrimSpace(c.Bucket) == "" {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(c.AuthMode))
	if mode == AuthGCPMetadata || mode == AuthAWSECS {
		return true
	}
	return strings.TrimSpace(c.AccessKey) != "" &&
		strings.TrimSpace(c.SecretKey) != ""
}

// ObjectInfo describes an object returned by ListObjects.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

// Client is a pure-Go AWS Signature Version 4 and GCS XML API object storage client.
type Client struct {
	Cfg                        Config
	HTTPClient                 *http.Client
	MetadataHTTPClient         *http.Client
	GCPMetadataURL             string
	ECSMetadataURL             string
	AllowInsecureBearerForTest bool
	Now                        func() time.Time
	MultipartThreshold         int64
	MultipartPartSize          int64

	gcpTokens *cachedBearerToken
	ecsCreds  *cachedAWSCreds
}

// New creates a new S3/GCS client with SSRF-safe dialing and redirect blocking.
func New(cfg Config) *Client {
	if strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = "auto"
	}
	return &Client{
		Cfg:                cfg,
		HTTPClient:         newSafeHTTPClient(60 * time.Second),
		Now:                func() time.Time { return time.Now().UTC() },
		MultipartThreshold: DefaultMultipartThreshold,
		MultipartPartSize:  DefaultMultipartPartSize,
		gcpTokens:          &cachedBearerToken{},
		ecsCreds:           &cachedAWSCreds{},
	}
}

func newSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	allowPrivate := strings.TrimSpace(os.Getenv("S3_ALLOW_PRIVATE")) == "1"
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve s3 host %q: %w", host, err)
			}
			lowerHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			allowLoopback := lowerHost == "localhost" || lowerHost == "127.0.0.1" || lowerHost == "::1"
			var safeIP net.IP
			for _, ipa := range ips {
				if allowLoopback && ipa.IP.IsLoopback() {
					safeIP = ipa.IP
					break
				}
				if !core.IsPrivateOrReservedIP(ipa.IP) {
					safeIP = ipa.IP
					break
				}
			}
			if safeIP == nil {
				return nil, fmt.Errorf("s3 endpoint %q resolves to blocked private/metadata address (set S3_ALLOW_PRIVATE=1 to allow private S3 endpoints)", host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Never follow redirects on SigV4-signed requests to prevent Authorization header leakage.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NormalizePrefix cleans an optional S3 key prefix (e.g. "/media/" -> "media").
func NormalizePrefix(prefix string) string {
	p := strings.TrimSpace(prefix)
	p = strings.ReplaceAll(p, `\`, "/")
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	clean := make([]string, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		clean = append(clean, seg)
	}
	return strings.Join(clean, "/")
}

// JoinKey joins a normalized optional prefix and a relative object key.
func JoinKey(prefix, rel string) string {
	p := NormalizePrefix(prefix)
	r := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(rel), `\`, "/"), "/")
	if p == "" {
		return r
	}
	if r == "" {
		return p
	}
	return p + "/" + r
}

func validateBucketName(bucket string) error {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return fmt.Errorf("s3 bucket is required")
	}
	if strings.ContainsAny(bucket, "/?#@\\ \t\r\n") || strings.Contains(bucket, "..") {
		return fmt.Errorf("invalid s3 bucket name %q", bucket)
	}
	return nil
}

// ObjectURL builds the full HTTP(S) URL for key (or bucket root when key is empty).
func (c *Client) ObjectURL(key string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.Cfg.Endpoint), "/")
	if base == "" {
		return "", fmt.Errorf("s3 endpoint is required")
	}
	if err := validateBucketName(c.Cfg.Bucket); err != nil {
		return "", err
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported s3 endpoint scheme %q", u.Scheme)
	}
	if u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("invalid s3 endpoint URL")
	}
	cleanKey := strings.TrimLeft(key, "/")
	if c.Cfg.PathStyle || strings.Contains(u.Host, "localhost") || strings.Contains(u.Host, "127.0.0.1") || strings.Contains(u.Host, "r2.cloudflarestorage.com") {
		if cleanKey == "" {
			u.Path = "/" + c.Cfg.Bucket
		} else {
			u.Path = "/" + c.Cfg.Bucket + "/" + cleanKey
		}
	} else {
		u.Host = c.Cfg.Bucket + "." + u.Host
		u.Path = "/" + cleanKey
	}
	return u.String(), nil
}

// SignRequest applies AWS Signature Version 4 (AWS4-HMAC-SHA256) headers to req.
func (c *Client) SignRequest(req *http.Request, payload []byte) {
	c.SignRequestWithHash(req, sha256Hex(payload))
}

// SignRequestWithHash applies AWS Signature Version 4 headers using a precomputed SHA-256 hex payload hash.
func (c *Client) SignRequestWithHash(req *http.Request, payloadHash string) {
	c.signRequestWithCreds(req, payloadHash, c.Cfg.AccessKey, c.Cfg.SecretKey, c.Cfg.SessionToken)
}

func (c *Client) signRequestWithCreds(req *http.Request, payloadHash, accessKey, secretKey, sessionToken string) {
	now := c.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalizeQuery(req.URL.Query())

	signedHeaderNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		signedHeaderNames = append(signedHeaderNames, "content-type")
	}
	if sessionToken != "" {
		signedHeaderNames = append(signedHeaderNames, "x-amz-security-token")
	}
	sort.Strings(signedHeaderNames)

	var canonicalHeaders strings.Builder
	for _, h := range signedHeaderNames {
		val := strings.TrimSpace(req.Header.Get(h))
		if h == "host" {
			val = req.URL.Host
		}
		canonicalHeaders.WriteString(h)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(val)
		canonicalHeaders.WriteByte('\n')
	}
	signedHeadersStr := strings.Join(signedHeaderNames, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeadersStr,
		payloadHash,
	}, "\n")

	region := strings.TrimSpace(c.Cfg.Region)
	if region == "" {
		region = "auto"
	}
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, scope, signedHeadersStr, signature,
	)
	req.Header.Set("Authorization", authHeader)
}

// PutObject uploads data to key in a single PUT request.
func (c *Client) PutObject(key, contentType string, data []byte) error {
	return c.PutObjectContext(context.Background(), key, contentType, data)
}

// PutObjectContext uploads data to key with context cancellation support.
func (c *Client) PutObjectContext(ctx context.Context, key, contentType string, data []byte) (err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = int64(len(data))
	if err := c.authorizeRequest(ctx, req, sha256Hex(data)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return fmt.Errorf("s3 PUT %s failed (%d): %w", key, resp.StatusCode, readErr)
		}
		return fmt.Errorf("s3 PUT %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// PutFile uploads filePath to key, using S3 multipart upload automatically for large files.
func (c *Client) PutFile(ctx context.Context, key, contentType, filePath string) error {
	fi, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	threshold := c.MultipartThreshold
	if threshold <= 0 {
		threshold = DefaultMultipartThreshold
	}
	if fi.Size() <= threshold {
		return c.putSingleFile(ctx, key, contentType, filePath, fi.Size())
	}
	return c.putMultipartFile(ctx, key, contentType, filePath, fi.Size())
}

func (c *Client) putSingleFile(ctx context.Context, key, contentType, filePath string, size int64) (err error) {
	hash, err := sha256FileHex(filePath)
	if err != nil {
		return err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, io.NopCloser(f))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = size
	if err := c.authorizeRequest(ctx, req, hash); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return fmt.Errorf("s3 PUT %s failed (%d): %w", key, resp.StatusCode, readErr)
		}
		return fmt.Errorf("s3 PUT %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

type initiateMultipartResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	UploadID string   `xml:"UploadId"`
}

type completeMultipartPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartRequest struct {
	XMLName xml.Name                `xml:"CompleteMultipartUpload"`
	Parts   []completeMultipartPart `xml:"Part"`
}

type completeMultipartResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

type s3ErrorResponse struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

func (c *Client) putMultipartFile(ctx context.Context, key, contentType, filePath string, size int64) (err error) {
	partSize := c.MultipartPartSize
	if partSize <= 0 {
		partSize = DefaultMultipartPartSize
	}
	uploadID, err := c.initiateMultipartUpload(ctx, key, contentType)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			abortErr := c.abortMultipartUpload(context.Background(), key, uploadID)
			if abortErr != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()

	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()

	buf := make([]byte, partSize)
	var parts []completeMultipartPart
	partNum := 1
	var offset int64
	for offset < size {
		toRead := partSize
		if remaining := size - offset; remaining < toRead {
			toRead = remaining
		}
		chunk := buf[:toRead]
		n, readErr := io.ReadFull(f, chunk)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return readErr
		}
		if n == 0 {
			break
		}
		etag, upErr := c.uploadPart(ctx, key, uploadID, partNum, chunk[:n])
		if upErr != nil {
			return upErr
		}
		parts = append(parts, completeMultipartPart{PartNumber: partNum, ETag: etag})
		offset += int64(n)
		partNum++
	}

	if err := c.completeMultipartUpload(ctx, key, uploadID, parts); err != nil {
		return err
	}
	completed = true
	return nil
}

func (c *Client) initiateMultipartUpload(ctx context.Context, key, contentType string) (uploadID string, err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("uploads", "")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return "", err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("s3 initiate multipart %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed initiateMultipartResult
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("parse initiate multipart response: %w", err)
	}
	if strings.TrimSpace(parsed.UploadID) == "" {
		return "", fmt.Errorf("s3 initiate multipart returned empty UploadId")
	}
	return parsed.UploadID, nil
}

func (c *Client) uploadPart(ctx context.Context, key, uploadID string, partNumber int, data []byte) (etag string, err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("partNumber", strconv.Itoa(partNumber))
	q.Set("uploadId", uploadID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	if err := c.authorizeRequest(ctx, req, sha256Hex(data)); err != nil {
		return "", err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return "", fmt.Errorf("s3 upload part %d for %s failed (%d): %w", partNumber, key, resp.StatusCode, readErr)
		}
		return "", fmt.Errorf("s3 upload part %d for %s failed (%d): %s", partNumber, key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	etag = strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		etag = `"` + sha256Hex(data)[:32] + `"`
	}
	return etag, nil
}

func (c *Client) completeMultipartUpload(ctx context.Context, key, uploadID string, parts []completeMultipartPart) (err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("uploadId", uploadID)
	u.RawQuery = q.Encode()

	payload, err := xml.Marshal(completeMultipartRequest{Parts: parts})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	req.ContentLength = int64(len(payload))
	if err := c.authorizeRequest(ctx, req, sha256Hex(payload)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return fmt.Errorf("read s3 complete multipart %s response (%d): %w", key, resp.StatusCode, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 complete multipart %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	trimmed := bytes.TrimSpace(body)
	var errResp s3ErrorResponse
	if len(trimmed) > 0 && xml.Unmarshal(trimmed, &errResp) == nil && errResp.XMLName.Local == "Error" {
		return fmt.Errorf("s3 complete multipart %s error (%s): %s", key, strings.TrimSpace(errResp.Code), strings.TrimSpace(errResp.Message))
	}
	var okResp completeMultipartResult
	if err := xml.Unmarshal(trimmed, &okResp); err != nil || okResp.XMLName.Local != "CompleteMultipartUploadResult" || (strings.TrimSpace(okResp.ETag) == "" && strings.TrimSpace(okResp.Key) == "" && strings.TrimSpace(okResp.Location) == "") {
		return fmt.Errorf("s3 complete multipart %s returned invalid confirmation payload: %s", key, strings.TrimSpace(string(trimmed)))
	}
	return nil
}

func (c *Client) abortMultipartUpload(ctx context.Context, key, uploadID string) (err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("uploadId", uploadID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 abort multipart %s failed (%d)", key, resp.StatusCode)
	}
	return nil
}

// GetObject fetches key into memory.
func (c *Client) GetObject(key string) ([]byte, error) {
	return c.GetObjectContext(context.Background(), key)
}

// GetObjectContext fetches key into memory with context support.
func (c *Client) GetObjectContext(ctx context.Context, key string) (data []byte, err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return nil, err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("s3 GET %s failed (%d)", key, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// HeadObjectContext fetches metadata for key without downloading its body.
func (c *Client) HeadObjectContext(ctx context.Context, key string) (meta *ObjectMeta, err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return nil, err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return nil, err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 HEAD %s failed (%d)", key, resp.StatusCode)
	}
	return &ObjectMeta{
		ContentType:   resp.Header.Get("Content-Type"),
		ContentLength: resp.ContentLength,
		ETag:          resp.Header.Get("ETag"),
		LastModified:  resp.Header.Get("Last-Modified"),
	}, nil
}

// OpenObjectContext streams an object with optional conditional GET / Range headers.
// The caller owns resp.Body when StatusCode is 200 or 206 and must close it.
func (c *Client) OpenObjectContext(ctx context.Context, key string, opts OpenOptions) (*ObjectStream, error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if opts.IfNoneMatch != "" {
		req.Header.Set("If-None-Match", opts.IfNoneMatch)
	}
	if opts.IfModifiedSince != "" {
		req.Header.Set("If-Modified-Since", opts.IfModifiedSince)
	}
	if opts.Range != "" {
		req.Header.Set("Range", opts.Range)
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return nil, err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.Join(ErrNotFound, resp.Body.Close())
	}
	if resp.StatusCode == http.StatusNotModified {
		if closeErr := resp.Body.Close(); closeErr != nil {
			return nil, closeErr
		}
		return &ObjectStream{
			StatusCode: http.StatusNotModified,
			Meta: ObjectMeta{
				ETag:         resp.Header.Get("ETag"),
				LastModified: resp.Header.Get("Last-Modified"),
			},
		}, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		closeErr := resp.Body.Close()
		return nil, errors.Join(fmt.Errorf("s3 GET %s failed (%d)", key, resp.StatusCode), closeErr)
	}
	return &ObjectStream{
		StatusCode: resp.StatusCode,
		Meta: ObjectMeta{
			ContentType:   resp.Header.Get("Content-Type"),
			ContentLength: resp.ContentLength,
			ContentRange:  resp.Header.Get("Content-Range"),
			ETag:          resp.Header.Get("ETag"),
			LastModified:  resp.Header.Get("Last-Modified"),
		},
		Body: resp.Body,
	}, nil
}

// DownloadFile streams key to destPath atomically via a temporary file.
func (c *Client) DownloadFile(ctx context.Context, key, destPath string) (err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("s3 GET %s failed (%d)", key, resp.StatusCode)
	}

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".s3-download-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
				err = errors.Join(err, rmErr)
			}
		}
	}()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		closeErr := tmp.Close()
		return errors.Join(err, closeErr)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	committed = true
	return nil
}

// DeleteObject removes key from the bucket.
func (c *Client) DeleteObject(key string) error {
	return c.DeleteObjectContext(context.Background(), key)
}

// DeleteObjectContext removes key from the bucket with context support.
func (c *Client) DeleteObjectContext(ctx context.Context, key string) (err error) {
	target, err := c.ObjectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 DELETE %s failed (%d)", key, resp.StatusCode)
	}
	return nil
}

type listBucketResultV2 struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
	} `xml:"Contents"`
}

// ListObjects lists all objects under prefix using S3 ListObjectsV2 pagination.
func (c *Client) ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	normPrefix := NormalizePrefix(prefix)
	if normPrefix != "" {
		normPrefix += "/"
	}
	baseURL, err := c.ObjectURL("")
	if err != nil {
		return nil, err
	}

	var out []ObjectInfo
	var token string
	const maxPages = 100
	for page := 0; page < maxPages; page++ {
		u, err := url.Parse(baseURL)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("list-type", "2")
		if normPrefix != "" {
			q.Set("prefix", normPrefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		u.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
			return nil, err
		}
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("s3 list objects failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var parsed listBucketResultV2
		if err := xml.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("parse s3 list objects XML: %w", err)
		}
		for _, item := range parsed.Contents {
			ts, parseErr := time.Parse(time.RFC3339Nano, item.LastModified)
			if parseErr != nil {
				if fallbackTS, fbErr := time.Parse(time.RFC3339, item.LastModified); fbErr == nil {
					ts = fallbackTS
				}
			}
			out = append(out, ObjectInfo{
				Key:          item.Key,
				Size:         item.Size,
				LastModified: ts.UTC(),
				ETag:         strings.Trim(item.ETag, `"`),
			})
		}
		if !parsed.IsTruncated || strings.TrimSpace(parsed.NextContinuationToken) == "" {
			break
		}
		token = parsed.NextContinuationToken
	}
	return out, nil
}

// TestConnection performs a bucket HEAD request to verify credentials and connectivity.
func (c *Client) TestConnection() (err error) {
	return c.TestConnectionContext(context.Background())
}

// TestConnectionContext performs a bucket HEAD request with context support.
func (c *Client) TestConnectionContext(ctx context.Context) (err error) {
	target, err := c.ObjectURL("")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return err
	}
	if err := c.authorizeRequest(ctx, req, sha256Hex(nil)); err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("bucket HEAD returned status %d", resp.StatusCode)
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256FileHex(path string) (hash string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func canonicalizeQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsPercentEncode(k)+"="+awsPercentEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

// awsPercentEncode encodes query keys/values per AWS SigV4 (RFC 3986, space as %20).
func awsPercentEncode(s string) string {
	escaped := url.QueryEscape(s)
	return strings.ReplaceAll(escaped, "+", "%20")
}
