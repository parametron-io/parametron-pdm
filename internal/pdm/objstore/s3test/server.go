// Package s3test provides a small in-memory S3-compatible HTTP fake for tests.
// It is not used by production code.
package s3test

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"
)

// Server is an in-memory path-style S3-compatible server.
type Server struct {
	HTTP     *httptest.Server
	mu       sync.Mutex
	Objects  map[string][]byte
	ModTimes map[string]time.Time
	PageSize int
}

// New starts a fake S3 server. Callers must Close it.
func New() *Server {
	server := &Server{Objects: map[string][]byte{}, ModTimes: map[string]time.Time{}}
	server.HTTP = httptest.NewServer(http.HandlerFunc(server.serve))
	return server
}

// Close stops the server.
func (s *Server) Close() {
	if s.HTTP != nil {
		s.HTTP.Close()
	}
}

// URL returns the fake server base URL.
func (s *Server) URL() string { return s.HTTP.URL }

// ObjectCount returns the number of stored objects.
func (s *Server) ObjectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Objects)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}
	if bucket != "pdm-objects" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if key == "" && (r.Method == http.MethodHead || r.Method == http.MethodGet) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			s.handleList(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if r.ContentLength < 0 {
			w.WriteHeader(http.StatusLengthRequired)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if expected := r.Header.Get("Content-MD5"); expected != "" {
			sum := md5.Sum(body)
			if base64.StdEncoding.EncodeToString(sum[:]) != expected {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		s.mu.Lock()
		if _, exists := s.Objects[key]; !exists {
			s.Objects[key] = body
			s.ModTimes[key] = time.Now().UTC().Truncate(time.Second)
		}
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		s.mu.Lock()
		body, exists := s.Objects[key]
		s.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.mu.Lock()
		body, exists := s.Objects[key]
		s.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.Objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	keys := make([]string, 0, len(s.Objects))
	for key := range s.Objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := 0
	if token := r.URL.Query().Get("continuation-token"); token != "" {
		_, _ = fmt.Sscanf(token, "%d", &start)
	}
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = 1000
	}
	end := start + pageSize
	if end > len(keys) {
		end = len(keys)
	}
	type entry struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type result struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool     `xml:"IsTruncated"`
		NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
		Contents              []entry  `xml:"Contents"`
	}
	response := result{IsTruncated: end < len(keys)}
	if response.IsTruncated {
		response.NextContinuationToken = fmt.Sprintf("%d", end)
	}
	for _, key := range keys[start:end] {
		body := s.Objects[key]
		modTime := s.ModTimes[key]
		response.Contents = append(response.Contents, entry{
			Key: key, Size: int64(len(body)), LastModified: modTime.Format(time.RFC3339),
		})
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(response)
}
