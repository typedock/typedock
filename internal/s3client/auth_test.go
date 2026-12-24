package s3client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGCPMetadataAuthAndTokenCaching(t *testing.T) {
	var metaCalls atomic.Int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaCalls.Add(1)
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor header", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"gcp-tok-123","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer metaSrv.Close()

	var lastAuth string
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodPut:
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if r.Header.Get("If-None-Match") == `"etag-1"` {
				w.Header().Set("ETag", `"etag-1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Content-Type", "image/webp")
			_, _ = w.Write([]byte("hello"))
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer storageSrv.Close()

	// Verify strict guard refuses sending GCP Bearer token to non-storage.googleapis.com endpoints.
	strictClient := New(Config{
		Endpoint:  storageSrv.URL,
		Bucket:    "priv-bucket",
		PathStyle: true,
		AuthMode:  AuthGCPMetadata,
	})
	strictClient.HTTPClient = storageSrv.Client()
	strictClient.MetadataHTTPClient = metaSrv.Client()
	strictClient.GCPMetadataURL = metaSrv.URL
	if err := strictClient.PutObjectContext(context.Background(), "uploads/a.webp", "image/webp", []byte("hello")); err == nil {
		t.Fatal("expected gcp-metadata to reject non-HTTPS/non-GCS endpoint")
	}

	// Allow test server for functional verification of caching, HEAD, GET, 304, DELETE.
	strictClient.AllowInsecureBearerForTest = true
	if err := strictClient.PutObjectContext(context.Background(), "uploads/a.webp", "image/webp", []byte("hello")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if lastAuth != "Bearer gcp-tok-123" {
		t.Fatalf("Authorization = %q, want Bearer gcp-tok-123", lastAuth)
	}
	meta, err := strictClient.HeadObjectContext(context.Background(), "uploads/a.webp")
	if err != nil || meta.ETag != `"etag-1"` {
		t.Fatalf("HeadObject = (%+v, %v)", meta, err)
	}
	stream304, err := strictClient.OpenObjectContext(context.Background(), "uploads/a.webp", OpenOptions{IfNoneMatch: `"etag-1"`})
	if err != nil || stream304.StatusCode != http.StatusNotModified {
		t.Fatalf("OpenObject 304 = (%+v, %v)", stream304, err)
	}
	stream200, err := strictClient.OpenObjectContext(context.Background(), "uploads/a.webp", OpenOptions{})
	if err != nil || stream200.StatusCode != http.StatusOK {
		t.Fatalf("OpenObject 200 = (%+v, %v)", stream200, err)
	}
	body, _ := io.ReadAll(stream200.Body)
	_ = stream200.Body.Close()
	if string(body) != "hello" {
		t.Fatalf("body = %q, want hello", string(body))
	}
	if err := strictClient.DeleteObjectContext(context.Background(), "uploads/a.webp"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if metaCalls.Load() != 1 {
		t.Fatalf("expected metadata token to be cached across requests, got %d fetches", metaCalls.Load())
	}
}

func TestAWSECSTaskRoleAuthIncludesSecurityToken(t *testing.T) {
	var ecsCalls atomic.Int32
	ecsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ecsCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		exp := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
		_, _ = w.Write([]byte(`{"AccessKeyId":"ASIAEXAMPLE","SecretAccessKey":"secret-val","Token":"sess-tok-xyz","Expiration":"` + exp + `"}`))
	}))
	defer ecsSrv.Close()

	var gotAuth, gotSecToken string
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSecToken = r.Header.Get("X-Amz-Security-Token")
		if r.URL.Path == "/my-bucket/missing" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()

	client := New(Config{
		Endpoint:  s3Srv.URL,
		Region:    "ap-northeast-1",
		Bucket:    "my-bucket",
		PathStyle: true,
		AuthMode:  AuthAWSECS,
	})
	client.HTTPClient = s3Srv.Client()
	client.MetadataHTTPClient = ecsSrv.Client()
	client.ECSMetadataURL = ecsSrv.URL

	if err := client.PutObjectContext(context.Background(), "uploads/test.txt", "text/plain", []byte("ok")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if gotSecToken != "sess-tok-xyz" {
		t.Fatalf("X-Amz-Security-Token = %q, want sess-tok-xyz", gotSecToken)
	}
	if !strings.Contains(gotAuth, "Credential=ASIAEXAMPLE/") || !strings.Contains(gotAuth, "x-amz-security-token") {
		t.Fatalf("unexpected SigV4 Authorization header: %q", gotAuth)
	}

	if _, err := client.HeadObjectContext(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404 HEAD, got %v", err)
	}
	if ecsCalls.Load() != 1 {
		t.Fatalf("expected ECS credentials to be cached, got %d fetches", ecsCalls.Load())
	}
}
