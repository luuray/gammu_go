package worker

import (
	"strings"
	"sync"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

// ResolvedSIM holds the resolved logical identity of the SIM card currently mounted on a TTY port.
type ResolvedSIM struct {
	EffectiveID   string   // Stable ID written to MySQL inbox.RecipientID, sentitems.SenderID, phones.ID
	Label         string   // Human-readable display label (e.g. "移动主卡")
	PrimaryAlias  string   // Preferred short token to suggest for `/send <alias> ...`
	Aliases       []string // All aliases bound to this SIM (runtime + config)
	PhoneNumber   string   // MSISDN from AT or supplemented from SIM profile
	ICCID         string   // ICCID from AT or matched profile
	MatchedConfig bool
}

// SIMResolver maps dynamic hardware/SIM readings (ICCID, MSISDN, IMEI) onto stable logical
// SIM identities using both static `config.yaml` `sims:` profiles and runtime `/alias` bindings.
type SIMResolver struct {
	mu             sync.RWMutex
	profiles       []config.SIMProfileConfig
	runtimeAliases map[string]store.SIMAliasRecord // keyed by SIMKey ("iccid:<canon>" or "num:<canon>")
}

// NewSIMResolver constructs a thread-safe SIMResolver.
func NewSIMResolver(profiles []config.SIMProfileConfig, persisted []store.SIMAliasRecord) *SIMResolver {
	pCopy := make([]config.SIMProfileConfig, len(profiles))
	copy(pCopy, profiles)

	rt := make(map[string]store.SIMAliasRecord, len(persisted))
	for _, rec := range persisted {
		if rec.SIMKey != "" && rec.Alias != "" {
			rt[rec.SIMKey] = rec
		}
	}
	return &SIMResolver{
		profiles:       pCopy,
		runtimeAliases: rt,
	}
}

// SIMKeyFor produces the canonical persistence key for a physical SIM card.
// Prefers ICCID (globally unique per SIM chip) and falls back to canonical phone number.
func SIMKeyFor(iccid, phoneNumber string) string {
	if c := config.CanonicalICCID(iccid); c != "" {
		return "iccid:" + c
	}
	if n := config.CanonicalPhoneDigits(phoneNumber); n != "" {
		return "num:" + n
	}
	return ""
}

// LoadRuntimeAliases merges persisted aliases loaded from MySQL into the resolver.
func (r *SIMResolver) LoadRuntimeAliases(records []store.SIMAliasRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range records {
		if rec.SIMKey != "" && rec.Alias != "" {
			r.runtimeAliases[rec.SIMKey] = rec
		}
	}
}

// SetRuntimeAlias registers or updates a runtime alias in memory, clearing any conflicting alias on another SIM.
func (r *SIMResolver) SetRuntimeAlias(rec store.SIMAliasRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, existing := range r.runtimeAliases {
		if strings.EqualFold(existing.Alias, rec.Alias) && k != rec.SIMKey {
			delete(r.runtimeAliases, k)
		}
	}
	r.runtimeAliases[rec.SIMKey] = rec
}

// knownICCIDs snapshots cards eligible to fill unassociated USB slots. A
// phone-only profile or alias is not evidence of a card's ICCID.
func (r *SIMResolver) knownICCIDs() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make(map[string]bool)
	for _, profile := range r.profiles {
		if id := config.CanonicalICCID(profile.ICCID); id != "" {
			ids[id] = true
		}
	}
	for _, alias := range r.runtimeAliases {
		if id := config.CanonicalICCID(alias.ICCID); id != "" {
			ids[id] = true
		}
	}
	return ids
}

// Resolve computes the current logical SIM identity for a TTY port given its live DeviceInfo.
func (r *SIMResolver) Resolve(devCfg config.DeviceConfig, info gammu.DeviceInfo) ResolvedSIM {
	r.mu.RLock()
	defer r.mu.RUnlock()

	canonICCID := config.CanonicalICCID(info.ICCID)
	canonNum := config.CanonicalPhoneDigits(info.PhoneNumber)

	var matched *config.SIMProfileConfig
	if canonICCID != "" {
		for i := range r.profiles {
			if config.CanonicalICCID(r.profiles[i].ICCID) == canonICCID {
				matched = &r.profiles[i]
				break
			}
		}
	}
	if matched == nil && canonNum != "" {
		for i := range r.profiles {
			if config.CanonicalPhoneDigits(r.profiles[i].PhoneNumber) == canonNum {
				matched = &r.profiles[i]
				break
			}
		}
	}

	phoneNum := strings.TrimSpace(info.PhoneNumber)
	iccid := strings.ToUpper(strings.TrimSpace(info.ICCID))
	if matched != nil {
		if phoneNum == "" {
			phoneNum = matched.PhoneNumber
		}
		if iccid == "" {
			iccid = matched.ICCID
		}
	}

	// Look up any runtime alias bound by ICCID or phone number.
	var rtAlias store.SIMAliasRecord
	hasRTAlias := false
	if c := config.CanonicalICCID(iccid); c != "" {
		if rec, ok := r.runtimeAliases["iccid:"+c]; ok {
			rtAlias = rec
			hasRTAlias = true
		}
	}
	if !hasRTAlias {
		if n := config.CanonicalPhoneDigits(phoneNum); n != "" {
			if rec, ok := r.runtimeAliases["num:"+n]; ok {
				rtAlias = rec
				hasRTAlias = true
			}
		}
	}

	// Merge aliases (runtime alias first so it becomes PrimaryAlias immediately).
	var aliases []string
	seenAlias := make(map[string]struct{})
	addAlias := func(a string) {
		a = strings.TrimSpace(a)
		if a == "" {
			return
		}
		key := strings.ToLower(a)
		if _, dup := seenAlias[key]; dup {
			return
		}
		seenAlias[key] = struct{}{}
		aliases = append(aliases, a)
	}
	if hasRTAlias {
		addAlias(rtAlias.Alias)
	}
	if matched != nil {
		for _, a := range matched.AllAliases() {
			addAlias(a)
		}
	}

	// Compute stable EffectiveID written into Gammu inbox.RecipientID / sentitems.SenderID / phones.ID.
	var effectiveID string
	switch {
	case matched != nil && matched.ID != "":
		effectiveID = matched.ID
	case hasRTAlias && rtAlias.Alias != "":
		effectiveID = rtAlias.Alias
	case phoneNum != "":
		effectiveID = phoneNum
	case iccid != "":
		effectiveID = iccid
	case strings.TrimSpace(info.IMEI) != "":
		effectiveID = strings.TrimSpace(info.IMEI)
	default:
		effectiveID = devCfg.SlotID()
	}

	// Compute user-friendly display label.
	var label string
	switch {
	case hasRTAlias && strings.TrimSpace(rtAlias.Label) != "":
		label = strings.TrimSpace(rtAlias.Label)
	case matched != nil && matched.Label != "":
		label = matched.Label
	case devCfg.Label != "" && len(r.profiles) == 0 && !hasRTAlias:
		// Legacy config where user put a custom label directly on devices[] without using sims[].
		label = devCfg.Label
	default:
		label = effectiveID
	}

	// Compute PrimaryAlias shown as the recommended `/send <target>` token in /devices.
	var primaryAlias string
	switch {
	case len(aliases) > 0:
		primaryAlias = aliases[0]
	case matched != nil && matched.ID != "":
		primaryAlias = matched.ID
	case phoneNum != "":
		primaryAlias = phoneNum
	case len(iccid) >= 6:
		primaryAlias = iccid[len(iccid)-6:]
	default:
		primaryAlias = effectiveID
	}

	return ResolvedSIM{
		EffectiveID:   effectiveID,
		Label:         label,
		PrimaryAlias:  primaryAlias,
		Aliases:       aliases,
		PhoneNumber:   phoneNum,
		ICCID:         iccid,
		MatchedConfig: matched != nil,
	}
}

// KnownProfileName checks if selector corresponds to a configured SIM profile or runtime alias
// (used to produce accurate "SIM currently offline" messages instead of "unknown device").
func (r *SIMResolver) KnownProfileName(selector string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	sel := strings.TrimSpace(selector)
	if sel == "" {
		return "", false
	}
	canonICCID := config.CanonicalICCID(sel)
	canonNum := config.CanonicalPhoneDigits(sel)

	for _, p := range r.profiles {
		if strings.EqualFold(p.ID, sel) || strings.EqualFold(p.Label, sel) {
			return formatProfileDesc(p.Label, p.ID), true
		}
		for _, a := range p.AllAliases() {
			if strings.EqualFold(a, sel) {
				return formatProfileDesc(p.Label, a), true
			}
		}
		if len(canonICCID) >= 18 && config.CanonicalICCID(p.ICCID) == canonICCID {
			return formatProfileDesc(p.Label, p.ID), true
		}
		if canonNum != "" && config.CanonicalPhoneDigits(p.PhoneNumber) == canonNum {
			return formatProfileDesc(p.Label, p.ID), true
		}
	}

	for _, rt := range r.runtimeAliases {
		if strings.EqualFold(rt.Alias, sel) || (rt.Label != "" && strings.EqualFold(rt.Label, sel)) {
			return formatProfileDesc(rt.Label, rt.Alias), true
		}
		if len(canonICCID) >= 18 && config.CanonicalICCID(rt.ICCID) == canonICCID {
			return formatProfileDesc(rt.Label, rt.Alias), true
		}
		if canonNum != "" && config.CanonicalPhoneDigits(rt.PhoneNumber) == canonNum {
			return formatProfileDesc(rt.Label, rt.Alias), true
		}
	}

	return "", false
}

func formatProfileDesc(label, id string) string {
	if label != "" && id != "" && label != id {
		return label + " [" + id + "]"
	}
	if label != "" {
		return label
	}
	return id
}
