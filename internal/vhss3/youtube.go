package vhss3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const youtubeUploadEndpoint = "https://www.googleapis.com/upload/youtube/v3/videos?uploadType=resumable&part=snippet,status"
const youtubeDeleteEndpoint = "https://www.googleapis.com/youtube/v3/videos"

type youtubeCredentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	TokenURI     string `json:"token_uri"`
}

type oauthToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
}

type YouTubeUploader struct {
	mu             sync.Mutex
	credentials    youtubeCredentials
	token          oauthToken
	privacy        string
	client         *http.Client
	uploadEndpoint string
	deleteEndpoint string
	now            func() time.Time
}

func NewYouTubeUploader(clientSecretsPath, tokenPath, privacy string, client *http.Client) (*YouTubeUploader, error) {
	credentialsData, err := os.ReadFile(clientSecretsPath)
	if err != nil {
		return nil, fmt.Errorf("read YouTube client secrets: %w", err)
	}
	var app struct {
		Installed youtubeCredentials `json:"installed"`
		Web       youtubeCredentials `json:"web"`
	}
	if err := json.Unmarshal(credentialsData, &app); err != nil {
		return nil, fmt.Errorf("parse YouTube client secrets: %w", err)
	}
	credentials := app.Installed
	if credentials.ClientID == "" {
		credentials = app.Web
	}
	if credentials.ClientID == "" || credentials.ClientSecret == "" || credentials.TokenURI == "" {
		return nil, errors.New("YouTube client secrets must include client_id, client_secret, and token_uri")
	}
	tokenData, err := os.ReadFile(tokenPath)
	if err != nil {
		return nil, fmt.Errorf("read YouTube OAuth token: %w", err)
	}
	var token oauthToken
	if err := json.Unmarshal(tokenData, &token); err != nil {
		return nil, fmt.Errorf("parse YouTube OAuth token: %w", err)
	}
	if token.RefreshToken == "" {
		return nil, errors.New("YouTube OAuth token must include a refresh_token")
	}
	if client == nil {
		client = &http.Client{}
	}
	return &YouTubeUploader{
		credentials:    credentials,
		token:          token,
		privacy:        privacy,
		client:         client,
		uploadEndpoint: youtubeUploadEndpoint,
		deleteEndpoint: youtubeDeleteEndpoint,
		now:            time.Now,
	}, nil
}

func (u *YouTubeUploader) Upload(ctx context.Context, videoPath, title, description string) (string, error) {
	file, err := os.Open(videoPath)
	if err != nil {
		return "", fmt.Errorf("open encoded video: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("stat encoded video: %w", err)
	}

	accessToken, err := u.accessToken(ctx)
	if err != nil {
		return "", err
	}
	metadata := struct {
		Snippet struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			CategoryID  string `json:"categoryId"`
		} `json:"snippet"`
		Status struct {
			PrivacyStatus string `json:"privacyStatus"`
		} `json:"status"`
	}{}
	metadata.Snippet.Title = title
	metadata.Snippet.Description = description
	metadata.Snippet.CategoryID = "22"
	metadata.Status.PrivacyStatus = u.privacy
	metadataBody, err := json.Marshal(metadata)
	if err != nil {
		return "", fmt.Errorf("encode YouTube video metadata: %w", err)
	}

	initRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, u.uploadEndpoint, bytes.NewReader(metadataBody))
	if err != nil {
		return "", fmt.Errorf("create YouTube upload request: %w", err)
	}
	initRequest.Header.Set("Authorization", "Bearer "+accessToken)
	initRequest.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initRequest.Header.Set("X-Upload-Content-Type", "video/mp4")
	initRequest.Header.Set("X-Upload-Content-Length", fmt.Sprint(info.Size()))
	initResponse, err := u.client.Do(initRequest)
	if err != nil {
		return "", fmt.Errorf("start YouTube resumable upload: %w", err)
	}
	if initResponse.StatusCode < 200 || initResponse.StatusCode >= 300 {
		err := responseError("start YouTube upload", initResponse)
		initResponse.Body.Close()
		return "", err
	}
	uploadURL := initResponse.Header.Get("Location")
	_, _ = io.Copy(io.Discard, io.LimitReader(initResponse.Body, 4096))
	_ = initResponse.Body.Close()
	if uploadURL == "" {
		return "", errors.New("YouTube did not return a resumable upload URL")
	}

	uploadRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, file)
	if err != nil {
		return "", fmt.Errorf("create YouTube media upload request: %w", err)
	}
	uploadRequest.Header.Set("Authorization", "Bearer "+accessToken)
	uploadRequest.Header.Set("Content-Type", "video/mp4")
	uploadRequest.ContentLength = info.Size()
	uploadResponse, err := u.client.Do(uploadRequest)
	if err != nil {
		return "", fmt.Errorf("upload video to YouTube: %w", err)
	}
	defer uploadResponse.Body.Close()
	if uploadResponse.StatusCode < 200 || uploadResponse.StatusCode >= 300 {
		return "", responseError("upload video to YouTube", uploadResponse)
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(uploadResponse.Body, 1<<20)).Decode(&result); err != nil {
		return "", fmt.Errorf("decode YouTube upload response: %w", err)
	}
	if result.ID == "" {
		return "", errors.New("YouTube upload response did not contain a video ID")
	}
	return result.ID, nil
}

func (u *YouTubeUploader) Delete(ctx context.Context, videoID string) error {
	if videoID == "" {
		return errors.New("YouTube video ID is required")
	}
	accessToken, err := u.accessToken(ctx)
	if err != nil {
		return err
	}
	endpoint, err := url.Parse(u.deleteEndpoint)
	if err != nil {
		return fmt.Errorf("parse YouTube delete endpoint: %w", err)
	}
	query := endpoint.Query()
	query.Set("id", videoID)
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("create YouTube video delete request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	response, err := u.client.Do(request)
	if err != nil {
		return fmt.Errorf("delete video from YouTube: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return responseError("delete video from YouTube", response)
	}
	return nil
}

func (u *YouTubeUploader) accessToken(ctx context.Context) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.token.AccessToken != "" && u.token.Expiry.After(u.now().Add(time.Minute)) {
		return u.token.AccessToken, nil
	}
	form := url.Values{
		"client_id":     {u.credentials.ClientID},
		"client_secret": {u.credentials.ClientSecret},
		"refresh_token": {u.token.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.credentials.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("create OAuth token request: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := u.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("refresh YouTube OAuth token: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", responseError("refresh YouTube OAuth token", response)
	}
	var refreshed struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&refreshed); err != nil {
		return "", fmt.Errorf("decode OAuth token response: %w", err)
	}
	if refreshed.AccessToken == "" || refreshed.ExpiresIn <= 0 {
		return "", errors.New("OAuth token response is missing an access token or expiry")
	}
	u.token.AccessToken = refreshed.AccessToken
	u.token.TokenType = refreshed.TokenType
	u.token.Expiry = u.now().Add(time.Duration(refreshed.ExpiresIn) * time.Second)
	return u.token.AccessToken, nil
}

func responseError(operation string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
	detail := strings.TrimSpace(string(body))
	if detail == "" {
		return fmt.Errorf("%s returned HTTP %d", operation, response.StatusCode)
	}
	return fmt.Errorf("%s returned HTTP %d: %s", operation, response.StatusCode, detail)
}
