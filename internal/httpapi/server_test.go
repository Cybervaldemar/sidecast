package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pion/webrtc/v4"
	"sidecast/internal/channels"
	"sidecast/internal/media"
)

func TestChannelAPIAndPrivateFiles(t *testing.T) {
	store, _ := channels.Open(t.TempDir())
	hub := media.New(webrtc.NewAPI(), webrtc.Configuration{}, 8)
	defer hub.Close()
	server := httptest.NewServer(New(store, hub, Config{}, fstest.MapFS{"index.html": {Data: []byte("<html>React</html>")}}))
	defer server.Close()
	request := func(method, path, secret, origin, body string) (int, []byte) {
		t.Helper()
		r, _ := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if secret != "" {
			r.Header.Set("Authorization", "Bearer "+secret)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	code, b := request("PUT", "/api/channels/cyber", "", "", "")
	if code != 200 {
		t.Fatalf("claim: %d %s", code, b)
	}
	var identity struct{ Token string }
	_ = json.Unmarshal(b, &identity)
	for _, tc := range []struct {
		method, path, secret, origin, body string
		want                               int
	}{
		{"PUT", "/api/channels/cyber", "", "", "", 409},
		{"PUT", "/api/channels/cyber", identity.Token, "", "", 200},
		{"POST", "/api/channels/cyber/publish", "wrong", "", `{}`, 403},
		{"POST", "/api/channels/cyber/publish", identity.Token, "", `{"videoBitrate":12000000}`, 400},
		{"DELETE", "/api/channels/cyber/publish/stale", "wrong", "", "", 403},
		{"DELETE", "/api/channels/cyber/publish/stale", identity.Token, "", "", 204},
		{"PUT", "/api/channels/other", "", "https://evil.example", "", 403},
		{"GET", "/watch/cyber", "", "", "", 200},
		{"HEAD", "/watch/cyber", "", "", "", 200},
		{"GET", "/data/channels.json", "", "", "", 404},
		{"GET", "/stable/server.js", "", "", "", 404},
		{"GET", "/api/nonexistent", "", "", "", 404},
		{"POST", "/api/channels/cyber/subscribe", "", "", strings.Repeat("x", 129*1024), 400},
	} {
		got, b := request(tc.method, tc.path, tc.secret, tc.origin, tc.body)
		if got != tc.want {
			t.Errorf("%s %s: %d want %d: %s", tc.method, tc.path, got, tc.want, b)
		}
	}
	_, b = request("GET", "/api/channels/cyber", "", "", "")
	var state struct{ Exists, Live bool }
	_ = json.Unmarshal(b, &state)
	if !state.Exists || state.Live {
		t.Fatal("channel must exist and wait offline")
	}
}

func TestSecurityPrivacyPreviewAuthRateLimitAndSSE(t *testing.T) {
	store, _ := channels.Open(t.TempDir())
	hub := media.New(webrtc.NewAPI(), webrtc.Configuration{}, 8)
	defer hub.Close()
	handler := New(store, hub, Config{PublicURL: "https://stream.example.com", LocalURL: "http://localhost:8080"}, fstest.MapFS{})

	// Remote requests must not leak LAN addresses or LocalURL when PublicURL is configured.
	remoteReq := httptest.NewRequest("GET", "https://stream.example.com/api/config", nil)
	remoteReq.RemoteAddr = "203.0.113.10:54321"
	remoteRec := httptest.NewRecorder()
	handler.ServeHTTP(remoteRec, remoteReq)
	var remoteCfg Config
	_ = json.Unmarshal(remoteRec.Body.Bytes(), &remoteCfg)
	if remoteCfg.LocalURL != "" || len(remoteCfg.Addresses) != 0 {
		t.Fatalf("remote config leaked LAN metadata: %+v", remoteCfg)
	}

	// Local loopback studio still sees LocalURL.
	localReq := httptest.NewRequest("GET", "http://localhost:8080/api/config", nil)
	localReq.RemoteAddr = "127.0.0.1:54321"
	localRec := httptest.NewRecorder()
	handler.ServeHTTP(localRec, localReq)
	var localCfg Config
	_ = json.Unmarshal(localRec.Body.Bytes(), &localCfg)
	if localCfg.LocalURL == "" {
		t.Fatal("local studio config omitted LocalURL")
	}

	// Strict Bearer token parsing: raw Authorization without Bearer prefix must be rejected.
	ownerToken, err := store.Claim("streamer", "")
	if err != nil {
		t.Fatal(err)
	}
	badAuthReq := httptest.NewRequest("DELETE", "http://localhost:8080/api/channels/streamer/publish/s1", nil)
	badAuthReq.Header.Set("Authorization", ownerToken)
	badAuthRec := httptest.NewRecorder()
	handler.ServeHTTP(badAuthRec, badAuthReq)
	if badAuthRec.Code != 403 {
		t.Fatalf("raw non-Bearer Authorization accepted: %d", badAuthRec.Code)
	}

	// Unauthenticated preview subscription must be rejected with 403.
	previewReq := httptest.NewRequest("POST", "http://localhost:8080/api/channels/streamer/subscribe", strings.NewReader(`{"preview":true,"description":{"type":"offer","sdp":"v=0"}}`))
	previewRec := httptest.NewRecorder()
	handler.ServeHTTP(previewRec, previewReq)
	if previewRec.Code != 403 {
		t.Fatalf("unauthenticated preview subscribe returned %d, want 403", previewRec.Code)
	}

	// Rate limit new channel creation from a single IP.
	var limited bool
	for i := range maxNewClaimsPerMinute + 3 {
		claimReq := httptest.NewRequest("PUT", fmt.Sprintf("http://localhost:8080/api/channels/user-%02d", i), nil)
		claimReq.RemoteAddr = "198.51.100.77:40000"
		claimRec := httptest.NewRecorder()
		handler.ServeHTTP(claimRec, claimReq)
		if claimRec.Code == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("new channel rate limiter did not trigger")
	}

	// SSE status endpoint pushes initial channel status immediately.
	ctx, cancel := context.WithCancel(context.Background())
	sseReq := httptest.NewRequest("GET", "http://localhost:8080/api/channels/streamer/events", nil).WithContext(ctx)
	sseRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(sseRec, sseReq)
	}()
	pub, err := hub.PublishNative("streamer", "sess-1", false, nil, media.DefaultVideoBitrate, webrtc.MimeTypeH265)
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	pub.Close()
	cancel()
	<-done
	if body := sseRec.Body.String(); !strings.Contains(body, "event: status") || !strings.Contains(body, `"nickname":"streamer"`) {
		t.Fatalf("unexpected SSE output: %s", body)
	}
}
