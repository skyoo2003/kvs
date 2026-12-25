package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

func newTestRequest(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()

	return httptest.NewRequestWithContext(t.Context(), method, target, body)
}

func TestHTTPHandlerHealth(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())
	req := newTestRequest(t, http.MethodGet, "/healthz", http.NoBody)
	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
	}
}

func TestHTTPHandlerPutGetDelete(t *testing.T) {
	const (
		key   = "language"
		value = "go"
	)

	handler := NewHTTPHandler(kvs.NewStore())

	putReq := newTestRequest(t, http.MethodPut, "/v1/keys/"+key, strings.NewReader(`{"value":"go"}`))
	putRes := httptest.NewRecorder()
	handler.ServeHTTP(putRes, putReq)
	if putRes.Code != http.StatusNoContent {
		t.Fatalf("put status = %d, want %d", putRes.Code, http.StatusNoContent)
	}

	getReq := newTestRequest(t, http.MethodGet, "/v1/keys/"+key, http.NoBody)
	getRes := httptest.NewRecorder()
	handler.ServeHTTP(getRes, getReq)
	if getRes.Code != http.StatusOK {
		t.Fatalf("get status = %d, want %d", getRes.Code, http.StatusOK)
	}

	var body getResponse
	if err := json.Unmarshal(getRes.Body.Bytes(), &body); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if body.Key != key || body.Value != value {
		t.Fatalf("get response = %+v, want key/value", body)
	}

	deleteReq := newTestRequest(t, http.MethodDelete, "/v1/keys/"+key, http.NoBody)
	deleteRes := httptest.NewRecorder()
	handler.ServeHTTP(deleteRes, deleteReq)
	if deleteRes.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want %d", deleteRes.Code, http.StatusNoContent)
	}
}

// TestHTTPHandlerRejectsUnsupportedMethod covers the promise the HTTP API page makes about every
// error carrying a JSON body, which a bare WriteHeader would break for 405 alone.
func TestHTTPHandlerRejectsUnsupportedMethod(t *testing.T) {
	for _, target := range []string{"/healthz", "/v1/keys/language"} {
		handler := NewHTTPHandler(kvs.NewStore())
		req := newTestRequest(t, http.MethodPost, target, http.NoBody)
		res := httptest.NewRecorder()

		handler.ServeHTTP(res, req)

		if res.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s status = %d, want %d", target, res.Code, http.StatusMethodNotAllowed)
		}
		if got := res.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("POST %s content type = %q, want application/json", target, got)
		}

		var body errorResponse
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Errorf("POST %s json.Unmarshal(%q) error = %v", target, res.Body.String(), err)
			continue
		}
		if body.Error == "" {
			t.Errorf("POST %s error message is empty", target)
		}
	}
}

func TestHTTPHandlerMissingKey(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())
	req := newTestRequest(t, http.MethodGet, "/v1/keys/missing", http.NoBody)
	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	if res.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusNotFound)
	}
}

func TestHTTPHandlerDeleteMissingKey(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())
	req := newTestRequest(t, http.MethodDelete, "/v1/keys/missing", http.NoBody)
	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	if res.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusNotFound)
	}
}

func TestHTTPHandlerPutOverwritesValue(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())

	firstReq := newTestRequest(t, http.MethodPut, "/v1/keys/language", strings.NewReader(`{"value":"go"}`))
	firstRes := httptest.NewRecorder()
	handler.ServeHTTP(firstRes, firstReq)

	secondReq := newTestRequest(t, http.MethodPut, "/v1/keys/language", strings.NewReader(`{"value":"rust"}`))
	secondRes := httptest.NewRecorder()
	handler.ServeHTTP(secondRes, secondReq)

	getReq := newTestRequest(t, http.MethodGet, "/v1/keys/language", http.NoBody)
	getRes := httptest.NewRecorder()
	handler.ServeHTTP(getRes, getReq)

	var body getResponse
	if err := json.Unmarshal(getRes.Body.Bytes(), &body); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if body.Value != "rust" {
		t.Fatalf("value = %q, want %q", body.Value, "rust")
	}
}

func TestHTTPHandlerSupportsSlashInKey(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())

	putReq := newTestRequest(t, http.MethodPut, "/v1/keys/team/backend", strings.NewReader(`{"value":"go"}`))
	putRes := httptest.NewRecorder()
	handler.ServeHTTP(putRes, putReq)

	getReq := newTestRequest(t, http.MethodGet, "/v1/keys/team/backend", http.NoBody)
	getRes := httptest.NewRecorder()
	handler.ServeHTTP(getRes, getReq)

	var body getResponse
	if err := json.Unmarshal(getRes.Body.Bytes(), &body); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if body.Key != "team/backend" {
		t.Fatalf("key = %q, want %q", body.Key, "team/backend")
	}
}

func TestHTTPHandlerRejectsInvalidBody(t *testing.T) {
	handler := NewHTTPHandler(kvs.NewStore())
	req := newTestRequest(t, http.MethodPut, "/v1/keys/language", strings.NewReader(`{"value":"go"`))
	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	if res.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusBadRequest)
	}
}

func TestHTTPHandlerRefusesWhatJSONCannotCarry(t *testing.T) {
	store := kvs.NewStore()
	if err := store.Put("binary", "\xff\xfe"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	handler := NewHTTPHandler(store)

	for _, tt := range []struct {
		name, method, target, body string
		want                       int
	}{
		{"binary value read", http.MethodGet, "/v1/keys/binary", "", http.StatusInternalServerError},
		{"binary value written", http.MethodPut, "/v1/keys/new", "{\"value\":\"\xff\xfe\"}", http.StatusBadRequest},
		{"binary key", http.MethodPut, "/v1/keys/%ff", `{"value":"v"}`, http.StatusBadRequest},
		{"text beyond ASCII", http.MethodPut, "/v1/keys/%ED%82%A4", `{"value":"값"}`, http.StatusNoContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, newTestRequest(t, tt.method, tt.target, strings.NewReader(tt.body)))

			if res.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", res.Code, tt.want, res.Body)
			}
		})
	}

	if _, err := store.Get("new"); !errors.Is(err, kvs.ErrKeyNotFound) {
		t.Errorf("Get() error = %v, want the refused write to store nothing", err)
	}
}

// A body without a value used to overwrite the key with an empty string.
func TestHTTPHandlerPutNeedsAValue(t *testing.T) {
	store := kvs.NewStore()
	handler := NewHTTPHandler(store)

	for _, tt := range []struct {
		body, stored string
		status       int
	}{
		{`{}`, "kept", http.StatusBadRequest},
		{`{"value":null}`, "kept", http.StatusBadRequest},
		{`{"value":""}`, "", http.StatusNoContent},
	} {
		if err := store.Put("language", "kept"); err != nil {
			t.Fatalf("Put() error = %v", err)
		}

		res := httptest.NewRecorder()
		handler.ServeHTTP(res, newTestRequest(t, http.MethodPut, "/v1/keys/language", strings.NewReader(tt.body)))
		if res.Code != tt.status {
			t.Errorf("PUT %s status = %d, want %d", tt.body, res.Code, tt.status)
		}
		if got, err := store.Get("language"); err != nil || got != tt.stored {
			t.Errorf("after PUT %s Get() = %q, %v, want %q", tt.body, got, err, tt.stored)
		}
	}
}

func TestHTTPHandlerLimitsTheBody(t *testing.T) {
	store := kvs.NewStore()
	handler := NewHTTPHandler(store)
	envelope := len(`{"value":""}`)

	for _, tt := range []struct{ size, want int }{
		{httpMaxBody, http.StatusNoContent},
		{httpMaxBody + 1, http.StatusRequestEntityTooLarge},
	} {
		body := `{"value":"` + strings.Repeat("x", tt.size-envelope) + `"}`
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, newTestRequest(t, http.MethodPut, "/v1/keys/big", strings.NewReader(body)))

		if res.Code != tt.want {
			t.Errorf("PUT of %d bytes status = %d, want %d", tt.size, res.Code, tt.want)
		}
	}
}

func TestHTTPReadyFollowsWhetherWritesAreTaken(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		want int
	}{
		"the leader":                     {want: http.StatusOK},
		"a follower with a leader":       {err: &kvs.NotLeaderError{Leader: "127.0.0.1:6381"}, want: http.StatusOK},
		"a node cut off from the others": {err: &kvs.NotLeaderError{}, want: http.StatusServiceUnavailable},
		"a node whose log failed":        {err: errors.New("disk full"), want: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			store := kvs.NewStore()
			store.SetReplicator(func(func(*kvs.Tx) error) (int64, error) { return 0, tt.err })
			handler := NewHTTPHandler(store)

			for path, want := range map[string]int{"/readyz": tt.want, "/healthz": http.StatusOK} {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, newTestRequest(t, http.MethodGet, path, http.NoBody))
				if recorder.Code != want {
					t.Errorf("GET %s = %d, want %d", path, recorder.Code, want)
				}
			}
		})
	}
}

func TestHTTPReadyOnASingleNode(t *testing.T) {
	store := kvs.NewStore()
	recorder := httptest.NewRecorder()
	NewHTTPHandler(store).ServeHTTP(recorder, newTestRequest(t, http.MethodGet, "/readyz", http.NoBody))
	if recorder.Code != http.StatusOK || store.Revision() != 0 {
		t.Errorf("GET /readyz = %d with revision %d after it, want %d and no write",
			recorder.Code, store.Revision(), http.StatusOK)
	}
}
