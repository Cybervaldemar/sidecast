package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"sidecast/internal/channels"
	"sidecast/internal/media"
	"sidecast/internal/network"
	"sidecast/internal/update"
)

type Config struct {
	PublicURL        string             `json:"publicUrl"`
	LocalURL         string             `json:"localUrl"`
	ICEServers       []webrtc.ICEServer `json:"iceServers"`
	MaxViewers       int                `json:"maxViewers"`
	MaxVideoBitrate  int                `json:"maxVideoBitrate"`
	ExperimentalHEVC bool               `json:"experimentalHEVC"`
	Addresses        []string           `json:"addresses"`
}

type Server struct {
	Store        *channels.Store
	Hub          *media.Hub
	Config       Config
	Assets       fs.FS
	negotiations chan struct{}
	claimsMu     sync.Mutex
	claimsByIP   map[string][]time.Time
}

const maxNewClaimsPerMinute = 15

func New(store *channels.Store, hub *media.Hub, config Config, assets fs.FS) http.Handler {
	config.MaxVideoBitrate = media.MaxVideoBitrate
	s := &Server{
		Store:        store,
		Hub:          hub,
		Config:       config,
		Assets:       assets,
		negotiations: make(chan struct{}, 32),
		claimsByIP:   map[string][]time.Time{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		cfg := s.Config
		if cfg.PublicURL != "" && !isLocalClient(r) {
			cfg.LocalURL = ""
			cfg.Addresses = []string{}
		} else {
			cfg.Addresses = network.Addresses()
		}
		reply(w, 200, cfg)
	})
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"status": "ok", "version": update.Version})
	})
	mux.HandleFunc("GET /api/channels/{nick}", s.status)
	mux.HandleFunc("GET /api/channels/{nick}/events", s.events)
	mux.HandleFunc("PUT /api/channels/{nick}", s.claim)
	mux.HandleFunc("POST /api/channels/{nick}/publish", s.publish)
	mux.HandleFunc("POST /api/channels/{nick}/publish/{session}/candidates", s.publishCandidate)
	mux.HandleFunc("DELETE /api/channels/{nick}/publish/{session}", s.stop)
	mux.HandleFunc("GET /api/channels/{nick}/publish/{session}/target", s.targetBitrate)
	mux.HandleFunc("GET /api/channels/{nick}/publish/{session}/events", s.publisherEvents)
	mux.HandleFunc("POST /api/channels/{nick}/subscribe", s.subscribe)
	mux.HandleFunc("POST /api/channels/{nick}/subscribe/{session}/{viewer}/candidates", s.subscribeCandidate)
	mux.HandleFunc("DELETE /api/channels/{nick}/subscribe/{session}/{viewer}", s.leave)
	mux.HandleFunc("/", s.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Host, r.Host) || (u.Scheme != "http" && u.Scheme != "https") {
				fail(w, 403, "origin_denied")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func isLocalClient(r *http.Request) bool {
	for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-IP"} {
		if r.Header.Get(header) != "" {
			return false
		}
	}
	if strings.EqualFold(r.Host, "wails.localhost") {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func clientKey(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if trimmed := strings.TrimSpace(first); trimmed != "" {
			return trimmed
		}
	}
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		return realIP
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) allowNewClaim(r *http.Request) bool {
	key := clientKey(r)
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	s.claimsMu.Lock()
	defer s.claimsMu.Unlock()
	recent := s.claimsByIP[key][:0]
	for _, stamp := range s.claimsByIP[key] {
		if stamp.After(cutoff) {
			recent = append(recent, stamp)
		}
	}
	if len(recent) >= maxNewClaimsPerMinute {
		s.claimsByIP[key] = recent
		return false
	}
	s.claimsByIP[key] = append(recent, now)
	if len(s.claimsByIP) > 2048 {
		for k, stamps := range s.claimsByIP {
			if len(stamps) == 0 || !stamps[len(stamps)-1].After(cutoff) {
				delete(s.claimsByIP, k)
			}
		}
	}
	return true
}

func reply(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, code int, reason string) {
	reply(w, code, map[string]string{"error": reason})
}
func token(r *http.Request) string {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}
func decode(w http.ResponseWriter, r *http.Request, dest any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 128*1024)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(dest); err != nil {
		fail(w, 400, "bad_request")
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "bad_request")
		return false
	}
	return true
}
func (s *Server) valid(w http.ResponseWriter, r *http.Request) bool {
	if !channels.Valid(r.PathValue("nick")) {
		fail(w, 400, "invalid_nickname")
		return false
	}
	return true
}
func (s *Server) authorized(w http.ResponseWriter, r *http.Request) bool {
	if !s.valid(w, r) {
		return false
	}
	if !s.Store.Owns(r.PathValue("nick"), token(r)) {
		fail(w, 403, "owner_required")
		return false
	}
	return true
}
func (s *Server) slot(w http.ResponseWriter) bool {
	select {
	case s.negotiations <- struct{}{}:
		return true
	default:
		fail(w, 503, "server_busy")
		return false
	}
}

type channelStatusPayload struct {
	media.Status
	Nickname string `json:"nickname"`
	Exists   bool   `json:"exists"`
}

func (s *Server) currentChannelStatus(nick string) channelStatusPayload {
	return channelStatusPayload{
		Status:   s.Hub.Status(nick),
		Nickname: nick,
		Exists:   s.Store.Exists(nick),
	}
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if !s.valid(w, r) {
		return
	}
	reply(w, 200, s.currentChannelStatus(r.PathValue("nick")))
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event string, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if !s.valid(w, r) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "streaming_unsupported")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	nick := r.PathValue("nick")
	updates, unsubscribe := s.Hub.Watch(nick)
	defer unsubscribe()

	last := s.currentChannelStatus(nick)
	if writeSSE(w, flusher, "status", last) != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			next := s.currentChannelStatus(nick)
			if next != last {
				last = next
				if writeSSE(w, flusher, "status", next) != nil {
					return
				}
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) publisherEvents(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "streaming_unsupported")
		return
	}
	nick := r.PathValue("nick")
	session := r.PathValue("session")
	bitrate, err := s.Hub.TargetBitrate(nick, session)
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	updates, unsubscribe := s.Hub.Watch(nick)
	defer unsubscribe()

	lastBitrate := bitrate
	if writeSSE(w, flusher, "target", map[string]int{"bitrate": lastBitrate}) != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			nextBitrate, targetErr := s.Hub.TargetBitrate(nick, session)
			if targetErr != nil {
				_ = writeSSE(w, flusher, "offline", map[string]string{"sessionId": session})
				return
			}
			if nextBitrate != lastBitrate {
				lastBitrate = nextBitrate
				if writeSSE(w, flusher, "target", map[string]int{"bitrate": nextBitrate}) != nil {
					return
				}
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request) {
	nick := r.PathValue("nick")
	if !channels.Valid(nick) {
		fail(w, 400, channels.ErrInvalid.Error())
		return
	}
	tok := token(r)
	if !s.Store.Exists(nick) && !s.allowNewClaim(r) {
		fail(w, 429, "rate_limited")
		return
	}
	secret, err := s.Store.Claim(nick, tok)
	switch {
	case errors.Is(err, channels.ErrTaken):
		fail(w, 409, err.Error())
	case errors.Is(err, channels.ErrInvalid):
		fail(w, 400, err.Error())
	case errors.Is(err, channels.ErrFull):
		fail(w, 503, err.Error())
	case err != nil:
		fail(w, 500, "storage_error")
	default:
		reply(w, 200, map[string]string{"nickname": nick, "token": secret})
	}
}

type negotiation struct {
	Description  webrtc.SessionDescription `json:"description"`
	Audio        bool                      `json:"audio"`
	VideoBitrate int                       `json:"videoBitrate"`
	Preview      bool                      `json:"preview"`
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) || !s.slot(w) {
		return
	}
	defer func() { <-s.negotiations }()
	var request negotiation
	if !decode(w, r, &request) {
		return
	}
	if request.VideoBitrate == 0 {
		request.VideoBitrate = media.DefaultVideoBitrate
	}
	if !media.ValidVideoBitrate(request.VideoBitrate) {
		fail(w, 400, media.ErrInvalidBitrate.Error())
		return
	}
	id := channels.Token()
	answer, err := s.Hub.Publish(r.Context(), r.PathValue("nick"), id, request.Audio, request.VideoBitrate, request.Description)
	if err != nil {
		if errors.Is(err, media.ErrBusy) {
			fail(w, 409, err.Error())
		} else {
			fail(w, 400, "negotiation_failed")
		}
		return
	}
	reply(w, 200, map[string]any{"description": answer, "sessionId": id})
}

func (s *Server) publishCandidate(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	var candidate webrtc.ICECandidateInit
	if !decode(w, r, &candidate) {
		return
	}
	if err := s.Hub.AddPublisherCandidate(r.PathValue("nick"), r.PathValue("session"), candidate); err != nil {
		if errors.Is(err, media.ErrOffline) {
			fail(w, 409, err.Error())
		} else {
			fail(w, 400, "invalid_candidate")
		}
		return
	}
	w.WriteHeader(204)
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	s.Hub.Stop(r.PathValue("nick"), r.PathValue("session"))
	w.WriteHeader(204)
}
func (s *Server) targetBitrate(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	bitrate, err := s.Hub.TargetBitrate(r.PathValue("nick"), r.PathValue("session"))
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	reply(w, 200, map[string]int{"bitrate": bitrate})
}
func (s *Server) subscribe(w http.ResponseWriter, r *http.Request) {
	if !s.valid(w, r) || !s.slot(w) {
		return
	}
	defer func() { <-s.negotiations }()
	var request negotiation
	if !decode(w, r, &request) {
		return
	}
	if request.Preview && !s.Store.Owns(r.PathValue("nick"), token(r)) {
		fail(w, 403, "owner_required")
		return
	}
	viewer := channels.Token()
	answer, session, err := s.Hub.Subscribe(r.Context(), r.PathValue("nick"), viewer, request.Description, request.Preview)
	if err != nil {
		switch {
		case errors.Is(err, media.ErrOffline):
			fail(w, 409, err.Error())
		case errors.Is(err, media.ErrFull):
			fail(w, 429, err.Error())
		default:
			fail(w, 400, "negotiation_failed")
		}
		return
	}
	reply(w, 200, map[string]any{"description": answer, "sessionId": session, "viewerId": viewer})
}

func (s *Server) subscribeCandidate(w http.ResponseWriter, r *http.Request) {
	if !s.valid(w, r) {
		return
	}
	var candidate webrtc.ICECandidateInit
	if !decode(w, r, &candidate) {
		return
	}
	if err := s.Hub.AddViewerCandidate(r.PathValue("nick"), r.PathValue("session"), r.PathValue("viewer"), candidate); err != nil {
		if errors.Is(err, media.ErrOffline) {
			fail(w, 409, err.Error())
		} else {
			fail(w, 400, "invalid_candidate")
		}
		return
	}
	w.WriteHeader(204)
}
func (s *Server) leave(w http.ResponseWriter, r *http.Request) {
	if !s.valid(w, r) {
		return
	}
	// Viewer IDs are unguessable capabilities, separate from public stream IDs.
	s.Hub.Leave(r.PathValue("nick"), r.PathValue("session"), r.PathValue("viewer"))
	w.WriteHeader(204)
}
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		fail(w, 405, "method_not_allowed")
		return
	}
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/") {
		fail(w, 404, "not_found")
		return
	}
	if path == "/" || path == "/studio" || (strings.HasPrefix(path, "/watch/") && channels.Valid(strings.TrimPrefix(path, "/watch/"))) {
		b, err := fs.ReadFile(s.Assets, "index.html")
		if err != nil {
			http.Error(w, "Build the frontend first: npm run build", 503)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method != "HEAD" {
			_, _ = w.Write(b)
		}
		return
	}
	if strings.HasPrefix(path, "/assets/") || path == "/favicon.svg" {
		http.FileServer(http.FS(s.Assets)).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}
