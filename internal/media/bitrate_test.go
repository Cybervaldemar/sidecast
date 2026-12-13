package media

import (
	"errors"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestTargetBitrateFollowsSlowestConnectedViewer(t *testing.T) {
	slow := &viewerPacer{started: true, feedbackRate: 8_000_000}
	fast := &viewerPacer{started: true, feedbackRate: 18_000_000}
	session := &Session{ID: "live", maxVideoBitrate: DefaultVideoBitrate, viewerPacers: map[string]*viewerPacer{}}
	hub := &Hub{sessions: map[string]*Session{"channel": session}}
	check := func(want int) {
		t.Helper()
		got, err := hub.TargetBitrate("channel", "live")
		if err != nil || got != want {
			t.Fatalf("target = %d, %v; want %d", got, err, want)
		}
	}
	check(DefaultVideoBitrate)
	session.viewerPacers["fast"] = fast
	check(DefaultVideoBitrate) // Sparse or startup traffic is not congestion.
	fast.congestedSince = time.Now().Add(-2 * time.Second)
	check(16_200_000)
	session.viewerPacers["slow"] = slow
	slow.congestedSince = time.Now().Add(-2 * time.Second)
	check(7_200_000)
	slow.closed = true
	check(16_200_000)
	session.maxVideoBitrate = 10_000_000
	check(10_000_000)
	session.maxVideoBitrate = 15_000_000
	check(15_000_000)
	session.maxVideoBitrate = 25_000_000
	check(16_200_000)
	session.maxVideoBitrate = MaxVideoBitrate
	check(16_200_000)
	fast.closed = true
	check(MaxVideoBitrate)
	if _, err := hub.TargetBitrate("channel", "old"); !errors.Is(err, ErrOffline) {
		t.Fatalf("stale publisher session accepted: %v", err)
	}
}

func TestTargetBitrateOutlierFloorAndPreviewExclusion(t *testing.T) {
	outlier := &viewerPacer{started: true, feedbackRate: 300_000, congestedSince: time.Now().Add(-2 * time.Second)}
	preview := &viewerPacer{started: true, feedbackRate: 200_000, congestedSince: time.Now().Add(-2 * time.Second)}
	session := &Session{
		ID:              "live",
		maxVideoBitrate: MaxVideoBitrate,
		viewers:         map[string]*webrtc.PeerConnection{"preview": nil},
		viewerPacers:    map[string]*viewerPacer{"preview": preview},
		previewViewers:  map[string]bool{"preview": true},
	}
	hub := &Hub{sessions: map[string]*Session{"channel": session}, maxViewers: 1}
	if status := hub.Status("channel"); status.Viewers != 0 {
		t.Fatalf("preview viewer leaked into public viewer count: %d", status.Viewers)
	}
	if !hub.HasSubscribers("channel", "live") {
		t.Fatal("HasSubscribers ignored active preview subscriber")
	}
	if got, err := hub.TargetBitrate("channel", "live"); err != nil || got != MaxVideoBitrate {
		t.Fatalf("preview pacer throttled stream: %d, %v", got, err)
	}
	session.viewerPacers["outlier"] = outlier
	if got, err := hub.TargetBitrate("channel", "live"); err != nil || got != MaxVideoBitrate/3 {
		t.Fatalf("outlier viewer dropped bitrate below floor: got %d, want %d (%v)", got, MaxVideoBitrate/3, err)
	}
}

func TestVideoBitrateChoices(t *testing.T) {
	for _, bitrate := range []int{10_000_000, 15_000_000, DefaultVideoBitrate, 25_000_000, MaxVideoBitrate} {
		if !ValidVideoBitrate(bitrate) {
			t.Fatalf("rejected supported bitrate %d", bitrate)
		}
	}
	for _, bitrate := range []int{0, 5_000_000, 12_000_000, 40_000_000} {
		if ValidVideoBitrate(bitrate) {
			t.Fatalf("accepted unsupported bitrate %d", bitrate)
		}
	}
}
