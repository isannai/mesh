package station

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fillReader yields 'a' forever, so a test can send a body of any size without
// holding it.
type fillReader struct{}

func (fillReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func bigBody(n int64) io.Reader { return io.LimitReader(fillReader{}, n) }

// A job body over the cap is answered 413 body_too_large, whether it says its
// length (refused before it is read) or not (refused once the read passes the cap).
func TestSubmitBodyOverCap(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer engine.Close()
	h, _ := newTestHandler(t, engine)

	for _, tc := range []struct {
		name     string
		declared int64
	}{
		{"declared length", maxRequestBody + 1},
		{"unknown length", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/svc/sd-api/v1/jobs", bigBody(maxRequestBody+1))
			req.ContentLength = tc.declared
			rec := httptest.NewRecorder()
			h.handleSubmitForService(rec, req, "sd-api")
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var got errorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("body is not JSON: %v (%s)", err, rec.Body.String())
			}
			if got.Reason != "body_too_large" {
				t.Errorf("reason = %q", got.Reason)
			}
		})
	}
}

// A body at the cap is read in full; only what passes it is refused.
func TestReadRequestBodyAtCap(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x", bigBody(maxRequestBody))
	req.ContentLength = -1
	body, err := readRequestBody(httptest.NewRecorder(), req)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if int64(len(body)) != maxRequestBody {
		t.Fatalf("read %d bytes, want %d", len(body), maxRequestBody)
	}

	small := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"prompt":"x"}`))
	if _, err := readRequestBody(httptest.NewRecorder(), small); err != nil {
		t.Fatalf("small body: %v", err)
	}
}
