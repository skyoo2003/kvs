package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// errNotUTF8 is what HTTP and gRPC say about a value only RESP can carry. Both send text, so they
// refuse the read instead of answering with altered bytes.
const errNotUTF8 = "stored value is not valid UTF-8: read it over the Redis API"

// httpMaxBody caps a PUT body, which is held in memory whole.
const httpMaxBody = 64 << 20

const (
	healthzPath = "/healthz"
	readyzPath  = "/readyz"
)

type httpHandler struct {
	store *kvs.Store
}

type putRequest struct {
	// A pointer tells a missing value from an empty one.
	Value *string `json:"value"`
}

type getResponse struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func NewHTTPHandler(store *kvs.Store) http.Handler {
	if store == nil {
		store = kvs.NewStore()
	}

	handler := &httpHandler{store: store}
	mux := http.NewServeMux()
	mux.HandleFunc(healthzPath, handler.handleHealth)
	mux.HandleFunc(readyzPath, handler.handleReady)
	mux.HandleFunc("/v1/keys/", handler.handleKey)

	return mux
}

func (h *httpHandler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	w.WriteHeader(http.StatusOK)
}

// handleReady reports whether this node answers reads and a write sent to it now would be taken, here or by
// the leader it would name. It finds out with a write that changes nothing, which leaves no trace in the log.
func (h *httpHandler) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	err := h.store.Write(func(*kvs.Tx) error { return nil })
	var notLeader *kvs.NotLeaderError
	if err != nil && (!errors.As(err, &notLeader) || notLeader.Leader == "") {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	// After the write, which is what lets a new leader catch up.
	if h.store.Loading() {
		writeJSONError(w, http.StatusServiceUnavailable, kvs.ErrLoading.Error())
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (h *httpHandler) handleKey(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/v1/keys/")
	if key == "" || key == r.URL.Path {
		writeJSONError(w, http.StatusBadRequest, "key is required")
		return
	}
	// JSON cannot carry such a key, so the reply would name a different one.
	if !utf8.ValidString(key) {
		writeJSONError(w, http.StatusBadRequest, "key is not valid UTF-8")
		return
	}

	switch r.Method {
	case http.MethodGet:
		h.handleGet(w, key)
	case http.MethodPut:
		h.handlePut(w, r, key)
	case http.MethodDelete:
		h.handleDelete(w, key)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *httpHandler) handleGet(w http.ResponseWriter, key string) {
	value, err := h.store.Get(key)
	if err != nil {
		if errors.Is(err, kvs.ErrKeyNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		if errors.Is(err, kvs.ErrLoading) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}

		writeJSONError(w, http.StatusInternalServerError, "failed to read key")
		return
	}

	stringValue, ok := value.(string)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "stored value is not a string")
		return
	}

	if !utf8.ValidString(stringValue) {
		writeJSONError(w, http.StatusInternalServerError, errNotUTF8)
		return
	}

	writeJSON(w, http.StatusOK, getResponse{Key: key, Value: stringValue})
}

func (h *httpHandler) handlePut(w http.ResponseWriter, r *http.Request, key string) {
	defer func() {
		_ = r.Body.Close()
	}()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpMaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body is larger than 64 MiB")
			return
		}

		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// The decoder would replace the bad bytes and store something the client never sent.
	if !utf8.Valid(body) {
		writeJSONError(w, http.StatusBadRequest, "request body is not valid UTF-8")
		return
	}

	var req putRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Value == nil {
		writeJSONError(w, http.StatusBadRequest, "value is required")
		return
	}

	if err := h.store.Put(key, *req.Value); err != nil {
		if errors.Is(err, kvs.ErrNotLeader) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, cluster.ErrWriteTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}

		writeJSONError(w, http.StatusInternalServerError, "failed to store key")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *httpHandler) handleDelete(w http.ResponseWriter, key string) {
	if err := h.store.Delete(key); err != nil {
		if errors.Is(err, kvs.ErrKeyNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		if errors.Is(err, kvs.ErrNotLeader) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}

		writeJSONError(w, http.StatusInternalServerError, "failed to delete key")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, statusCode int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, statusCode int, message string) {
	writeJSON(w, statusCode, errorResponse{Error: message})
}
