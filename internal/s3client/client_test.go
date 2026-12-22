package s3client

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeAndJoinKey(t *testing.T) {
	if got := NormalizePrefix(" /media//sub/ "); got != "media/sub" {
		t.Fatalf("NormalizePrefix = %q, want media/sub", got)
	}
	if got := NormalizePrefix("../media/./site"); got != "media/site" {
		t.Fatalf("NormalizePrefix traversal = %q, want media/site", got)
	}
	if got := JoinKey("", "uploads/2026/a.jpg"); got != "uploads/2026/a.jpg" {
		t.Fatalf("JoinKey empty prefix = %q", got)
	}
	if got := JoinKey("/site-a/", "/uploads/2026/a.jpg"); got != "site-a/uploads/2026/a.jpg" {
		t.Fatalf("JoinKey with prefix = %q", got)
	}
}

func TestMultipartUploadListAndDownloadFile(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	uploads := map[string]map[int][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/my-bucket/")
		q := r.URL.Query()

		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			uploads["up-1"] = map[int][]byte{}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") != "":
			partNum, _ := strconv.Atoi(q.Get("partNumber"))
			b, _ := io.ReadAll(r.Body)
			uploads[q.Get("uploadId")][partNum] = b
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNum))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Get("uploadId") != "":
			var req completeMultipartRequest
			body, _ := io.ReadAll(r.Body)
			_ = xml.Unmarshal(body, &req)
			var combined bytes.Buffer
			for _, p := range req.Parts {
				combined.Write(uploads[q.Get("uploadId")][p.PartNumber])
			}
			objects[key] = combined.Bytes()
			delete(uploads, q.Get("uploadId"))
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Bucket>my-bucket</Bucket><Key>` + key + `</Key><ETag>"combined-etag"</ETag></CompleteMultipartUploadResult>`))
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[key] = b
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && q.Get("list-type") == "2":
			prefix := q.Get("prefix")
			keys := make([]string, 0, len(objects))
			for k := range objects {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			var xmlBuf strings.Builder
			xmlBuf.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for _, k := range keys {
				xmlBuf.WriteString(fmt.Sprintf(`<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-12-22T10:00:00Z</LastModified><ETag>"abc"</ETag></Contents>`, k, len(objects[k])))
			}
			xmlBuf.WriteString(`</ListBucketResult>`)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(xmlBuf.String()))
		case r.Method == http.MethodGet:
			b, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client := New(Config{
		Endpoint:  srv.URL,
		Region:    "auto",
		Bucket:    "my-bucket",
		AccessKey: "AKIA_TEST",
		SecretKey: "SECRET_TEST",
		PathStyle: true,
	})
	client.HTTPClient = srv.Client()
	client.MultipartThreshold = 64
	client.MultipartPartSize = 30

	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "large.bin")
	payload := bytes.Repeat([]byte("0123456789"), 10) // 100 bytes -> 4 multipart chunks
	if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := client.PutFile(ctx, "backups/20261222-abcd/large.bin", "application/zip", srcFile); err != nil {
		t.Fatalf("PutFile multipart: %v", err)
	}

	list, err := client.ListObjects(ctx, "backups/20261222-abcd")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(list) != 1 || list[0].Key != "backups/20261222-abcd/large.bin" || list[0].Size != 100 {
		t.Fatalf("unexpected list result: %#v", list)
	}

	dstFile := filepath.Join(tmp, "downloaded.bin")
	if err := client.DownloadFile(ctx, list[0].Key, dstFile); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded payload mismatch: got %d bytes", len(got))
	}
}

func TestMultipartCompleteRejectsHTTP200XMLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-err</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") != "":
			w.Header().Set("ETag", `"part-1"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Get("uploadId") != "":
			// Amazon S3 can return HTTP 200 with an embedded XML <Error> body.
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>We encountered an internal error. Please try again.</Message></Error>`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client := New(Config{
		Endpoint:  srv.URL,
		Region:    "auto",
		Bucket:    "my-bucket",
		AccessKey: "AKIA_TEST",
		SecretKey: "SECRET_TEST",
		PathStyle: true,
	})
	client.HTTPClient = srv.Client()
	client.MultipartThreshold = 16
	client.MultipartPartSize = 16

	srcFile := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(srcFile, bytes.Repeat([]byte("a"), 40), 0o600); err != nil {
		t.Fatal(err)
	}
	err := client.PutFile(context.Background(), "backups/big.zip", "application/zip", srcFile)
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("expected HTTP 200 XML error to fail PutFile, got err=%v", err)
	}
}
