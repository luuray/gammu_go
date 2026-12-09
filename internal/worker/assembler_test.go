package worker

import (
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/gammu"
)

func TestMultipartAssemblerCompleteAcrossPolls(t *testing.T) {
	asm := NewMultipartAssembler(30 * time.Second)
	t0 := time.Date(2026, 12, 9, 23, 10, 0, 0, time.Local)

	// Poll 1: parts 1/3 and 3/3 arrive, part 2/3 still in transit over the air.
	poll1 := []gammu.LinkedSMSGroup{
		{
			DecodedText: "",
			Parts: []gammu.RawSMSPart{
				{Location: 12, SenderNumber: "10086", ReceivingTime: t0.Add(2 * time.Second), HasUDH: true, UDHRef: 0xAA, PartNumber: 3, AllParts: 3, Text: "第三段"},
				{Location: 10, SenderNumber: "10086", ReceivingTime: t0, HasUDH: true, UDHRef: 0xAA, PartNumber: 1, AllParts: 3, Text: "第一段"},
			},
		},
	}

	ready := asm.Process(poll1, t0)
	if len(ready) != 0 {
		t.Fatalf("expected 0 ready messages while part 2/3 missing, got %d", len(ready))
	}
	if asm.PendingCount() != 1 {
		t.Fatalf("expected 1 pending multipart entry, got %d", asm.PendingCount())
	}

	// Poll 2 (5 seconds later): part 2/3 arrives; libgammu links all 3 parts together.
	poll2 := []gammu.LinkedSMSGroup{
		{
			DecodedText: "第一段第二段第三段",
			Parts: []gammu.RawSMSPart{
				{Location: 12, SenderNumber: "10086", ReceivingTime: t0.Add(2 * time.Second), HasUDH: true, UDHRef: 0xAA, PartNumber: 3, AllParts: 3, Text: "第三段"},
				{Location: 10, SenderNumber: "10086", ReceivingTime: t0, HasUDH: true, UDHRef: 0xAA, PartNumber: 1, AllParts: 3, Text: "第一段"},
				{Location: 11, SenderNumber: "10086", ReceivingTime: t0.Add(1 * time.Second), HasUDH: true, UDHRef: 0xAA, PartNumber: 2, AllParts: 3, Text: "第二段"},
			},
		},
	}

	ready = asm.Process(poll2, t0.Add(5*time.Second))
	if len(ready) != 1 {
		t.Fatalf("expected 1 assembled message on poll 2, got %d", len(ready))
	}
	if ready[0].FullText != "第一段第二段第三段" {
		t.Errorf("unexpected FullText %q", ready[0].FullText)
	}
	if ready[0].PartInfo != "3/3" || ready[0].Incomplete {
		t.Errorf("unexpected PartInfo=%q Incomplete=%v", ready[0].PartInfo, ready[0].Incomplete)
	}
	if len(ready[0].Locations) != 3 || ready[0].Locations[0] != 10 || ready[0].Locations[1] != 11 || ready[0].Locations[2] != 12 {
		t.Errorf("expected sorted locations [10 11 12], got %v", ready[0].Locations)
	}
	if asm.PendingCount() != 0 {
		t.Errorf("expected 0 pending entries after completion, got %d", asm.PendingCount())
	}
}

func TestMultipartAssemblerTimeoutFallback(t *testing.T) {
	asm := NewMultipartAssembler(30 * time.Second)
	t0 := time.Date(2026, 12, 9, 23, 15, 0, 0, time.Local)

	incomplete := []gammu.LinkedSMSGroup{
		{
			Parts: []gammu.RawSMSPart{
				{Location: 21, SenderNumber: "10010", ReceivingTime: t0, HasUDH: true, UDHRef: 0x42, PartNumber: 2, AllParts: 3, Text: "B部分"},
				{Location: 20, SenderNumber: "10010", ReceivingTime: t0, HasUDH: true, UDHRef: 0x42, PartNumber: 1, AllParts: 3, Text: "A部分"},
			},
		},
	}

	if got := asm.Process(incomplete, t0); len(got) != 0 {
		t.Fatalf("expected hold at t0, got %d", len(got))
	}
	if got := asm.Process(incomplete, t0.Add(20*time.Second)); len(got) != 0 {
		t.Fatalf("expected still held at t0+20s, got %d", len(got))
	}

	// At t0+31s timeout expires -> flush stitched available parts and return both locations for deletion.
	ready := asm.Process(incomplete, t0.Add(31*time.Second))
	if len(ready) != 1 {
		t.Fatalf("expected timeout flush of 1 message, got %d", len(ready))
	}
	if !ready[0].Incomplete {
		t.Errorf("expected Incomplete=true on timeout flush")
	}
	if ready[0].FullText != "A部分B部分" {
		t.Errorf("expected ordered fallback stitching A部分B部分, got %q", ready[0].FullText)
	}
	if len(ready[0].Locations) != 2 {
		t.Errorf("expected 2 locations to delete, got %v", ready[0].Locations)
	}
}
