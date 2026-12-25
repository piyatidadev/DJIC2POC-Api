package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// video sends the aircraft's test picture with FFmpeg, one at a time.
type video struct {
	ctx context.Context
	o   options
	log *slog.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
}

// ffmpegArgs is a moving test picture with a clock, encoded like Pilot 2's:
// H.264 without B-frames (WebRTC cannot show them), a key frame each second.
func ffmpegArgs(url string) []string {
	return strings.Fields("-hide_banner -loglevel error -re -f lavfi -i testsrc2=size=1280x720:rate=30 " +
		"-c:v libx264 -preset ultrafast -tune zerolatency -profile:v baseline -pix_fmt yuv420p -g 30 -b:v 1500k -an -f flv " + url)
}

func (v *video) start(url string) error {
	v.stop()
	cmd := strings.Fields(v.o.FFmpeg)
	ctx, cancel := context.WithCancel(v.ctx)
	c := exec.CommandContext(ctx, cmd[0], append(cmd[1:], ffmpegArgs(url)...)...) //nolint:gosec // the operator's own -ffmpeg
	stdin, err := c.StdinPipe()
	if err != nil {
		cancel()
		return err
	}
	// "q" ends FFmpeg cleanly, also behind `docker exec -i`, where killing the
	// local command would leave it running.
	c.Cancel = func() error { _, err := stdin.Write([]byte("q")); return err }
	c.WaitDelay = 3 * time.Second
	if err := c.Start(); err != nil {
		cancel()
		return err
	}
	v.mu.Lock()
	v.cancel = cancel
	v.mu.Unlock()
	go func() {
		err := c.Wait()
		v.log.Info("live picture ended", "err", err)
	}()
	return nil
}

func (v *video) stop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
}

// onService answers a service call. Pilot 2 gives a non-zero result to one it
// cannot do.
func (g *gateway) onService(ctx context.Context, payload []byte) {
	var m struct {
		TID    string          `json:"tid"`
		BID    string          `json:"bid"`
		Method string          `json:"method"`
		Raw    json.RawMessage `json:"data"`
	}
	var data struct {
		URL     string `json:"url"`
		VideoID string `json:"video_id"`
		Type    string `json:"video_type"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	_ = json.Unmarshal(m.Raw, &data) // data is null for some methods
	result := 0
	switch m.Method {
	case "live_start_push":
		if err := g.video.start(data.URL); err != nil {
			g.log.Error("live_start_push: FFmpeg did not start, see -ffmpeg", "err", err)
			result = 1
		}
		data.Type = "wide"
	case "live_lens_change": // the test picture stays the same
	case "live_stop_push":
		g.video.stop()
	default:
		var ok bool
		if result, ok = g.pilot.handle(ctx, m.Method, m.BID, m.Raw); !ok {
			result = 1
		}
	}
	g.log.Info("service call", "method", m.Method, "result", result)
	if err := g.publish(ctx, "thing/product/"+g.p.RCSN+"/services_reply", map[string]any{
		"tid": m.TID, "bid": m.BID, "timestamp": time.Now().UnixMilli(), "method": m.Method,
		"data": map[string]any{"result": result},
	}); err != nil {
		g.log.Warn("services_reply", "err", err)
	}
	if result != 0 || data.Type == "" {
		return
	}
	if err := g.publish(ctx, "thing/product/"+g.p.RCSN+"/state", map[string]any{
		"tid": uuid.NewString(), "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(), "gateway": g.p.RCSN,
		"data": map[string]any{"live_status": []map[string]any{{
			"video_id": data.VideoID, "video_type": data.Type, "video_quality": 3, "status": 1, "error_status": 0,
		}}},
	}); err != nil {
		g.log.Warn("live_status", "err", err)
	}
}

// sendLiveCapacity reports the aircraft's cameras, as Pilot 2 does when they
// change: the FPV camera and the main one.
func (g *gateway) sendLiveCapacity(ctx context.Context) error {
	camera := func(index string, lenses ...string) map[string]any {
		return map[string]any{
			"camera_index": index, "available_video_number": 1, "coexist_video_number_max": 1,
			"video_list": []map[string]any{{"video_index": "normal-0", "video_type": "normal", "switchable_video_types": lenses}},
		}
	}
	return g.publish(ctx, "thing/product/"+g.p.RCSN+"/state", map[string]any{
		"tid": uuid.NewString(), "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(), "gateway": g.p.RCSN,
		"data": map[string]any{"live_capacity": map[string]any{
			"available_video_number": 2, "coexist_video_number_max": 1,
			"device_list": []map[string]any{{
				"sn": g.p.AircraftSN, "available_video_number": 2, "coexist_video_number_max": 1,
				"camera_list": []map[string]any{camera("39-0-7", "normal"), camera("99-0-0", "wide", "zoom", "thermal")},
			}},
		}},
	})
}
