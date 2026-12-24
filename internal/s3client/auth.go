package s3client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
	"golang.org/x/sync/singleflight"
)

const (
	// AuthSigV4 authenticates using static AWS Signature Version 4 credentials.
	AuthSigV4 = "sigv4"
	// AuthGCPMetadata authenticates to GCS XML API using the Cloud Run / GCE metadata server token.
	AuthGCPMetadata = "gcp-metadata"
	// AuthAWSECS authenticates to S3 using the ECS Fargate task role credentials endpoint.
	AuthAWSECS = "aws-ecs"

	defaultGCPMetadataTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	defaultECSMetadataHost     = "http://169.254.170.2"
	defaultGCSEndpoint         = "https://storage.googleapis.com"
	tokenRefreshSkew           = 60 * time.Second
)

// ErrNotFound is returned when an object does not exist in remote storage.
var ErrNotFound = errors.New("object not found")

// ObjectMeta describes metadata returned by HEAD or GET operations.
type ObjectMeta struct {
	ContentType   string
	ContentLength int64
	ContentRange  string
	ETag          string
	LastModified  string
}

// OpenOptions carries conditional and range headers for streaming object reads.
type OpenOptions struct {
	IfNoneMatch     string
	IfModifiedSince string
	Range           string
}

// ObjectStream holds the HTTP status, headers, and readable body from OpenObjectContext.
type ObjectStream struct {
	StatusCode int
	Meta       ObjectMeta
	Body       io.ReadCloser
}

type cachedBearerToken struct {
	mu        sync.RWMutex
	token     string
	expiresAt time.Time
	sf        singleflight.Group
}

type cachedAWSCreds struct {
	mu           sync.RWMutex
	accessKey    string
	secretKey    string
	sessionToken string
	expiresAt    time.Time
	sf           singleflight.Group
}

// NewFromCoreConfig builds an object storage client from core.Config stateless settings.
// Returns the configured client, a normalized driver label ("gcs" or "s3"), or an error.
func NewFromCoreConfig(cfg *core.Config) (*Client, string, error) {
	if cfg == nil {
		return nil, "", fmt.Errorf("config is nil")
	}
	scheme, bucket, prefix, err := core.ParseMediaURI(cfg.MediaURI)
	if err != nil {
		return nil, "", err
	}
	authMode := strings.ToLower(strings.TrimSpace(cfg.S3Auth))
	if authMode == "" {
		if scheme == "gs" {
			authMode = AuthGCPMetadata
		} else {
			authMode = AuthSigV4
		}
	}

	endpoint := strings.TrimSpace(cfg.S3Endpoint)
	region := strings.TrimSpace(cfg.S3Region)
	pathStyle := cfg.S3PathStyle
	driverName := "s3"

	if scheme == "gs" {
		driverName = "gcs"
		if endpoint == "" {
			endpoint = defaultGCSEndpoint
		}
		if region == "" {
			region = "auto"
		}
		pathStyle = true
	} else {
		if region == "" {
			region = strings.TrimSpace(os.Getenv("AWS_REGION"))
		}
		if region == "" {
			region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
		}
		if region == "" {
			region = "us-east-1"
		}
		if endpoint == "" {
			endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
		}
	}

	s3Cfg := Config{
		Endpoint:  endpoint,
		Region:    region,
		Bucket:    bucket,
		AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey,
		Prefix:    prefix,
		PathStyle: pathStyle,
		AuthMode:  authMode,
	}
	return New(s3Cfg), driverName, nil
}

func newMetadataHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) effectiveAuthMode() string {
	mode := strings.ToLower(strings.TrimSpace(c.Cfg.AuthMode))
	if mode == "" {
		return AuthSigV4
	}
	return mode
}

// authorizeRequest attaches either SigV4 (static or ECS task role) or GCP OAuth2 Bearer headers.
func (c *Client) authorizeRequest(ctx context.Context, req *http.Request, payloadHash string) error {
	switch c.effectiveAuthMode() {
	case AuthSigV4:
		c.SignRequestWithHash(req, payloadHash)
		return nil
	case AuthGCPMetadata:
		if !c.AllowInsecureBearerForTest {
			if !strings.EqualFold(req.URL.Scheme, "https") || !strings.EqualFold(req.URL.Hostname(), "storage.googleapis.com") {
				return fmt.Errorf("gcp-metadata bearer tokens may only be sent to https://storage.googleapis.com")
			}
		}
		tok, err := c.fetchGCPToken(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return nil
	case AuthAWSECS:
		ak, sk, st, err := c.fetchECSCredentials(ctx)
		if err != nil {
			return err
		}
		c.signRequestWithCreds(req, payloadHash, ak, sk, st)
		return nil
	default:
		return fmt.Errorf("unsupported S3 auth mode %q", c.Cfg.AuthMode)
	}
}

func (c *Client) fetchGCPToken(ctx context.Context) (string, error) {
	now := c.Now().UTC()
	if c.gcpTokens == nil {
		c.gcpTokens = &cachedBearerToken{}
	}
	c.gcpTokens.mu.RLock()
	if c.gcpTokens.token != "" && now.Add(tokenRefreshSkew).Before(c.gcpTokens.expiresAt) {
		tok := c.gcpTokens.token
		c.gcpTokens.mu.RUnlock()
		return tok, nil
	}
	c.gcpTokens.mu.RUnlock()

	v, err, _ := c.gcpTokens.sf.Do("token", func() (any, error) {
		nowInner := c.Now().UTC()
		c.gcpTokens.mu.RLock()
		if c.gcpTokens.token != "" && nowInner.Add(tokenRefreshSkew).Before(c.gcpTokens.expiresAt) {
			tok := c.gcpTokens.token
			c.gcpTokens.mu.RUnlock()
			return tok, nil
		}
		c.gcpTokens.mu.RUnlock()

		metaURL := c.GCPMetadataURL
		if metaURL == "" {
			metaURL = defaultGCPMetadataTokenURL
		}
		httpClient := c.MetadataHTTPClient
		if httpClient == nil {
			httpClient = newMetadataHTTPClient()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
		if err != nil {
			return "", fmt.Errorf("build gcp metadata token request: %w", err)
		}
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("fetch gcp metadata token: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return "", errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return "", closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("gcp metadata token returned status %d", resp.StatusCode)
		}
		var parsed struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
			TokenType   string `json:"token_type"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return "", fmt.Errorf("parse gcp metadata token response: %w", err)
		}
		if strings.TrimSpace(parsed.AccessToken) == "" {
			return "", fmt.Errorf("gcp metadata token response missing access_token")
		}
		expSec := parsed.ExpiresIn
		if expSec <= 0 {
			expSec = 300
		}
		c.gcpTokens.mu.Lock()
		c.gcpTokens.token = parsed.AccessToken
		c.gcpTokens.expiresAt = nowInner.Add(time.Duration(expSec) * time.Second)
		c.gcpTokens.mu.Unlock()
		return parsed.AccessToken, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

type ecsCredsResult struct {
	accessKey    string
	secretKey    string
	sessionToken string
}

func (c *Client) fetchECSCredentials(ctx context.Context) (string, string, string, error) {
	now := c.Now().UTC()
	if c.ecsCreds == nil {
		c.ecsCreds = &cachedAWSCreds{}
	}
	c.ecsCreds.mu.RLock()
	if c.ecsCreds.accessKey != "" && now.Add(tokenRefreshSkew).Before(c.ecsCreds.expiresAt) {
		ak, sk, st := c.ecsCreds.accessKey, c.ecsCreds.secretKey, c.ecsCreds.sessionToken
		c.ecsCreds.mu.RUnlock()
		return ak, sk, st, nil
	}
	c.ecsCreds.mu.RUnlock()

	v, err, _ := c.ecsCreds.sf.Do("ecs", func() (any, error) {
		nowInner := c.Now().UTC()
		c.ecsCreds.mu.RLock()
		if c.ecsCreds.accessKey != "" && nowInner.Add(tokenRefreshSkew).Before(c.ecsCreds.expiresAt) {
			res := ecsCredsResult{
				accessKey:    c.ecsCreds.accessKey,
				secretKey:    c.ecsCreds.secretKey,
				sessionToken: c.ecsCreds.sessionToken,
			}
			c.ecsCreds.mu.RUnlock()
			return res, nil
		}
		c.ecsCreds.mu.RUnlock()

		endpoint := c.ECSMetadataURL
		if endpoint == "" {
			relURI := strings.TrimSpace(os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"))
			if relURI == "" {
				return ecsCredsResult{}, fmt.Errorf("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI is not set for S3_AUTH=aws-ecs")
			}
			if !strings.HasPrefix(relURI, "/") {
				return ecsCredsResult{}, fmt.Errorf("invalid AWS_CONTAINER_CREDENTIALS_RELATIVE_URI")
			}
			endpoint = defaultECSMetadataHost + relURI
		}
		httpClient := c.MetadataHTTPClient
		if httpClient == nil {
			httpClient = newMetadataHTTPClient()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return ecsCredsResult{}, fmt.Errorf("build ecs credentials request: %w", err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return ecsCredsResult{}, fmt.Errorf("fetch ecs task role credentials: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return ecsCredsResult{}, errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return ecsCredsResult{}, closeErr
		}
		if resp.StatusCode != http.StatusOK {
			return ecsCredsResult{}, fmt.Errorf("ecs credentials endpoint returned status %d", resp.StatusCode)
		}
		var parsed struct {
			AccessKeyID     string `json:"AccessKeyId"`
			SecretAccessKey string `json:"SecretAccessKey"`
			Token           string `json:"Token"`
			Expiration      string `json:"Expiration"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return ecsCredsResult{}, fmt.Errorf("parse ecs credentials response: %w", err)
		}
		if strings.TrimSpace(parsed.AccessKeyID) == "" || strings.TrimSpace(parsed.SecretAccessKey) == "" {
			return ecsCredsResult{}, fmt.Errorf("ecs credentials response missing access keys")
		}
		exp := nowInner.Add(15 * time.Minute)
		if strings.TrimSpace(parsed.Expiration) != "" {
			if t, pErr := time.Parse(time.RFC3339, parsed.Expiration); pErr == nil {
				exp = t.UTC()
			}
		}
		c.ecsCreds.mu.Lock()
		c.ecsCreds.accessKey = parsed.AccessKeyID
		c.ecsCreds.secretKey = parsed.SecretAccessKey
		c.ecsCreds.sessionToken = parsed.Token
		c.ecsCreds.expiresAt = exp
		c.ecsCreds.mu.Unlock()
		return ecsCredsResult{
			accessKey:    parsed.AccessKeyID,
			secretKey:    parsed.SecretAccessKey,
			sessionToken: parsed.Token,
		}, nil
	})
	if err != nil {
		return "", "", "", err
	}
	res := v.(ecsCredsResult)
	return res.accessKey, res.secretKey, res.sessionToken, nil
}
