package hub

import (
	"testing"

	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

func TestPublishAndDropSlow(t *testing.T) {
	h := New(2)
	fast, slow := h.Subscribe(), h.Subscribe()
	h.Publish(domain.Event{Type: "live", SN: "A"})
	h.Publish(domain.Event{Type: "live", SN: "B"})
	<-fast.C
	<-fast.C
	h.Publish(domain.Event{Type: "live", SN: "C"}) // slow is full → dropped
	if e := <-fast.C; e.SN != "C" {
		t.Fatalf("fast got %v", e)
	}
	n := 0
	for range slow.C { // drains the 2 buffered events, then sees the close
		n++
	}
	if n != 2 {
		t.Fatalf("slow got %d events before close", n)
	}
	if h.Count() != 1 {
		t.Fatalf("count %d", h.Count())
	}
	h.Unsubscribe(slow) // already dropped: no panic
	h.Unsubscribe(fast)
	if _, ok := <-fast.C; ok {
		t.Fatal("fast not closed")
	}
}
