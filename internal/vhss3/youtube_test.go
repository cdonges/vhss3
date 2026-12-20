package vhss3

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestYouTubeResumableUpload(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("token method = %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse token form: %v", err)
		}
		if r.Form.Get("refresh_token") != "refresh" {
			t.Errorf("refresh token = %q", r.Form.Get("refresh_token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"access","expires_in":3600,"token_type":"Bearer"}`)
	})
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer access" {
			t.Errorf("unexpected upload initiation request: %s %s", r.Method, r.Header.Get("Authorization"))
		}
		var metadata struct {
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
			Status struct {
				Privacy string `json:"privacyStatus"`
			} `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil {
			t.Errorf("decode metadata: %v", err)
		}
		if metadata.Snippet.Title != "vhss3: bucket/key" || metadata.Status.Privacy != "private" {
			t.Errorf("unexpected video metadata: %+v", metadata)
		}
		w.Header().Set("Location", "http://"+r.Host+"/media")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/media", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.Header.Get("Authorization") != "Bearer access" {
			t.Errorf("unexpected media upload request: %s %s", r.Method, r.Header.Get("Authorization"))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "encoded video" {
			t.Errorf("uploaded body = %q, err = %v", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"video-id"}`)
	})
	mux.HandleFunc("/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.Header.Get("Authorization") != "Bearer access" || r.URL.Query().Get("id") != "video-id" {
			t.Errorf("unexpected video delete request: %s %s", r.Method, r.URL.String())
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/delete-missing", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()

	videoPath := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(videoPath, []byte("encoded video"), 0o600); err != nil {
		t.Fatal(err)
	}
	uploader := &YouTubeUploader{
		credentials: youtubeCredentials{
			ClientID:     "client",
			ClientSecret: "secret",
			TokenURI:     httpServer.URL + "/token",
		},
		token:          oauthToken{RefreshToken: "refresh"},
		privacy:        "private",
		client:         httpServer.Client(),
		uploadEndpoint: httpServer.URL + "/start",
		deleteEndpoint: httpServer.URL + "/delete",
		now:            time.Now,
	}
	id, err := uploader.Upload(context.Background(), videoPath, "vhss3: bucket/key", "description")
	if err != nil {
		t.Fatal(err)
	}
	if id != "video-id" {
		t.Fatalf("video ID = %q, want video-id", id)
	}
	if !strings.HasPrefix(uploader.token.AccessToken, "access") {
		t.Fatalf("access token was not refreshed: %q", uploader.token.AccessToken)
	}
	if err := uploader.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	uploader.deleteEndpoint = httpServer.URL + "/delete-missing"
	if err := uploader.Delete(context.Background(), "already-gone"); err != nil {
		t.Fatalf("deleting an already-missing YouTube video: %v", err)
	}
}
