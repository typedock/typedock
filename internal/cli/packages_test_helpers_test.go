package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func sha256HexCLI(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func jsonMarshalCLI(v any) ([]byte, error) {
	return json.Marshal(v)
}

func timeNowFixed() time.Time {
	return time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)
}

func timeHour() time.Duration {
	return time.Hour
}

func newLocalRegistryServer(
	t *testing.T,
	mu *sync.RWMutex,
	catRaw, sigRaw *[]byte,
	zips map[string][]byte,
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		cB := *catRaw
		sB := *sigRaw
		mu.RUnlock()
		switch r.URL.Path {
		case "/v2/catalog.json":
			if _, wErr := w.Write(cB); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
			return
		case "/v2/catalog.json.sig":
			if _, wErr := w.Write(sB); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
			return
		}
		if body, ok := zips[r.URL.Path]; ok {
			if _, wErr := w.Write(body); wErr != nil {
				t.Errorf("write zip: %v", wErr)
			}
			return
		}
		http.NotFound(w, r)
	}))
}
