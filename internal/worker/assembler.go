package worker

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

type multipartKey struct {
	Sender   string
	UDHRef   int
	AllParts int
}

// ReadyMessage is an assembled SMS (single-part, complete multipart, or timeout-flushed partial)
// ready to be persisted to MySQL and subsequently deleted from SIM/modem locations.
type ReadyMessage struct {
	SenderNumber  string
	SMSCNumber    string
	ReceivingTime time.Time
	Coding        string
	Class         int
	FullText      string
	PartInfo      string
	Incomplete    bool
	Parts         []store.SMSPartRecord
	PartKeys      []store.PartKey
	Locations     []int
}

// MultipartAssembler tracks incomplete UDH-concatenated SMS fragments across poll cycles
// while leaving incomplete parts safely on SIM until either all parts arrive or timeout elapses.
type MultipartAssembler struct {
	timeout   time.Duration
	firstSeen map[multipartKey]time.Time
}

// NewMultipartAssembler creates a per-device multipart SMS assembler.
func NewMultipartAssembler(timeout time.Duration) *MultipartAssembler {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &MultipartAssembler{
		timeout:   timeout,
		firstSeen: make(map[multipartKey]time.Time),
	}
}

// Process evaluates all linked SMS groups returned by one poll cycle and returns only
// messages that are ready to store and delete.
func (a *MultipartAssembler) Process(groups []gammu.LinkedSMSGroup, now time.Time) []ReadyMessage {
	activeKeys := make(map[multipartKey]struct{})
	var ready []ReadyMessage

	for _, grp := range groups {
		if len(grp.Parts) == 0 {
			continue
		}

		parts := make([]gammu.RawSMSPart, len(grp.Parts))
		copy(parts, grp.Parts)
		sort.SliceStable(parts, func(i, j int) bool {
			if parts[i].PartNumber != parts[j].PartNumber {
				return parts[i].PartNumber < parts[j].PartNumber
			}
			return parts[i].Location < parts[j].Location
		})

		first := parts[0]
		expectedParts := 1
		hasMultipart := false
		for _, p := range parts {
			if p.HasUDH && p.AllParts > 1 {
				hasMultipart = true
				if p.AllParts > expectedParts {
					expectedParts = p.AllParts
				}
			}
		}

		if !hasMultipart {
			ready = append(ready, buildReadyMessage(grp.DecodedText, parts, expectedParts, false))
			continue
		}

		uniquePartNums := make(map[int]struct{}, len(parts))
		for _, p := range parts {
			if p.PartNumber > 0 {
				uniquePartNums[p.PartNumber] = struct{}{}
			}
		}
		receivedCount := len(uniquePartNums)
		if receivedCount == 0 {
			receivedCount = len(parts)
		}

		key := multipartKey{
			Sender:   first.SenderNumber,
			UDHRef:   first.UDHRef,
			AllParts: expectedParts,
		}

		if receivedCount >= expectedParts {
			delete(a.firstSeen, key)
			ready = append(ready, buildReadyMessage(grp.DecodedText, parts, expectedParts, false))
			continue
		}

		activeKeys[key] = struct{}{}
		seenAt, exists := a.firstSeen[key]
		if !exists {
			a.firstSeen[key] = now
			continue
		}

		if now.Sub(seenAt) >= a.timeout {
			delete(a.firstSeen, key)
			delete(activeKeys, key)
			ready = append(ready, buildReadyMessage(grp.DecodedText, parts, expectedParts, true))
		}
	}

	// Garbage-collect stale tracking entries no longer present on SIM.
	for k := range a.firstSeen {
		if _, ok := activeKeys[k]; !ok {
			delete(a.firstSeen, k)
		}
	}

	return ready
}

// PendingCount returns how many incomplete multipart messages are currently awaiting remaining fragments.
func (a *MultipartAssembler) PendingCount() int {
	return len(a.firstSeen)
}

// Reset clears all in-memory multipart timers (called on TTY disconnect so stale timers
// from a previous SIM never affect a different SIM that later enumerates onto this port).
func (a *MultipartAssembler) Reset() {
	a.firstSeen = make(map[multipartKey]time.Time)
}

func buildReadyMessage(decodedText string, parts []gammu.RawSMSPart, expectedParts int, incomplete bool) ReadyMessage {
	first := parts[0]

	fullText := decodedText
	if incomplete || fullText == "" {
		// When incomplete (or if libgammu multipart decoder returned empty), stitch parts in PartNumber order.
		var sb strings.Builder
		for _, p := range parts {
			sb.WriteString(p.Text)
		}
		if sb.Len() > 0 {
			fullText = sb.String()
		}
	}

	recvTime := first.ReceivingTime
	for _, p := range parts[1:] {
		if !p.ReceivingTime.IsZero() && (recvTime.IsZero() || p.ReceivingTime.Before(recvTime)) {
			recvTime = p.ReceivingTime
		}
	}
	if recvTime.IsZero() {
		recvTime = time.Now()
	}

	partRecords := make([]store.SMSPartRecord, 0, len(parts))
	keys := make([]store.PartKey, 0, len(parts))
	locations := make([]int, 0, len(parts))
	seenLoc := make(map[int]struct{}, len(parts))

	for _, p := range parts {
		keys = append(keys, partKey(p))
		partRecords = append(partRecords, store.SMSPartRecord{
			ReceivingTime: p.ReceivingTime,
			SenderNumber:  p.SenderNumber,
			SMSCNumber:    p.SMSCNumber,
			Coding:        p.Coding,
			UDH:           append([]byte(nil), p.UDH...),
			Class:         p.Class,
			TextDecoded:   p.Text,
		})
		if _, dup := seenLoc[p.Location]; !dup {
			seenLoc[p.Location] = struct{}{}
			locations = append(locations, p.Location)
		}
	}

	partInfo := fmt.Sprintf("%d/%d", len(parts), expectedParts)
	if incomplete {
		partInfo = fmt.Sprintf("%d/%d (超时兜底拼接)", len(parts), expectedParts)
	}

	return ReadyMessage{
		SenderNumber:  first.SenderNumber,
		SMSCNumber:    first.SMSCNumber,
		ReceivingTime: recvTime,
		Coding:        first.Coding,
		Class:         first.Class,
		FullText:      fullText,
		PartInfo:      partInfo,
		Incomplete:    incomplete,
		Parts:         partRecords,
		PartKeys:      keys,
		Locations:     locations,
	}
}
