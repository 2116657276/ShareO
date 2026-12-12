package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type fakeImageSearchPosts struct {
	posts []model.Post
}

func TestImageSearchPageContract(t *testing.T) {
	content, err := os.ReadFile("../../web/templates/search/image_search.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(content)
	for _, required := range []string{
		"/api/v1/search",
		"/api/v1/search/images",
		"1–200",
		"searchResults",
		"mode",
		"imageSearchEmpty",
		"imageSearchUnavailable",
		"/post/${postID}",
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("image search page missing %q", required)
		}
	}
}

func (f *fakeImageSearchPosts) FindByIDs(_ []int64) ([]model.Post, error) {
	return f.posts, nil
}

func TestImageSearchDeduplicatesPostsAndHidesObjectKey(t *testing.T) {
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"image_id":11,"post_id":1,"object_key":"posts/medium/a.jpg","score":0.9},{"image_id":12,"post_id":1,"object_key":"posts/medium/b.jpg","score":0.8},{"image_id":21,"post_id":2,"object_key":"posts/medium/c.jpg","score":0.7}]}`))
	}))
	defer ai.Close()

	h := NewImageSearchHandler(&fakeImageSearchPosts{posts: []model.Post{{ID: 1}, {ID: 2}}})
	if h.scoreThreshold != defaultImageSearchScoreThreshold {
		t.Fatalf("score threshold=%v, want %v", h.scoreThreshold, defaultImageSearchScoreThreshold)
	}
	h.aiBaseURL = ai.URL
	h.client = ai.Client()
	router := chi.NewRouter()
	router.Get("/api/v1/search/images", h.Search)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=山&limit=2", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Data struct {
			Results []struct {
				PostID   int64  `json:"post_id"`
				ImageID  int64  `json:"image_id"`
				ImageURL string `json:"image_url"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Results) != 2 || response.Data.Results[0].ImageID != 11 {
		t.Fatalf("unexpected results: %+v", response.Data.Results)
	}
	if response.Data.Results[0].ImageURL != "/api/v1/images/posts/medium/a.jpg" {
		t.Fatalf("unexpected image url: %s", response.Data.Results[0].ImageURL)
	}
	if bytes.Contains(recorder.Body.Bytes(), []byte("object_key")) {
		t.Fatal("public response must not expose object_key")
	}
}

func TestImageSearchFiltersLowConfidenceResults(t *testing.T) {
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"image_id":11,"post_id":1,"object_key":"posts/medium/a.jpg","score":0.42},{"image_id":21,"post_id":2,"object_key":"posts/medium/b.jpg","score":0.38}]}`))
	}))
	defer ai.Close()

	h := NewImageSearchHandler(&fakeImageSearchPosts{posts: []model.Post{{ID: 1}, {ID: 2}}})
	h.aiBaseURL = ai.URL
	h.client = ai.Client()
	router := chi.NewRouter()
	router.Get("/api/v1/search/images", h.Search)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=月球", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Data struct {
			Results []struct {
				PostID int64 `json:"post_id"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Results) != 1 || response.Data.Results[0].PostID != 1 {
		t.Fatalf("low-confidence result was not filtered: %+v", response.Data.Results)
	}
}

func TestImageSearchMapsAITimeoutToServiceUnavailable(t *testing.T) {
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer ai.Close()
	h := NewImageSearchHandler(&fakeImageSearchPosts{})
	h.aiBaseURL = ai.URL
	h.client = &http.Client{Timeout: 5 * time.Millisecond}
	router := chi.NewRouter()
	router.Get("/api/v1/search/images", h.Search)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=山", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestImageSearchCacheInvalidationPreventsStaleInFlightWrite(t *testing.T) {
	var hits atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			close(inFlight)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"image_id":11,"post_id":1,"object_key":"posts/medium/a.jpg","score":0.9}]}`))
	}))
	defer ai.Close()

	h := NewImageSearchHandler(&fakeImageSearchPosts{posts: []model.Post{{ID: 1}}})
	h.aiBaseURL = ai.URL
	h.client = ai.Client()
	r := chi.NewRouter()
	r.Get("/api/v1/search/images", h.Search)

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=雪山", nil))
		done <- rec.Code
	}()
	<-inFlight
	service.InvalidateSearchCaches()
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("1st status=%d", code)
	}

	// 2nd request must miss because invalidation happened while 1st was in flight.
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=雪山", nil))
	if rec2.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("2nd status=%d hits=%d, want 200 and 2", rec2.Code, hits.Load())
	}

	// 3rd request hits cache.
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=雪山", nil))
	if rec3.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("3rd status=%d hits=%d, want 200 and 2 (cache hit)", rec3.Code, hits.Load())
	}

	// Explicit invalidation causes 4th request to re-fetch.
	service.InvalidateSearchCaches()
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/api/v1/search/images?q=雪山", nil))
	if rec4.Code != http.StatusOK || hits.Load() != 3 {
		t.Fatalf("4th status=%d hits=%d, want 200 and 3", rec4.Code, hits.Load())
	}
}
