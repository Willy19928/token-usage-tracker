package model

import "strings"

const (
	ModeStandard  = "standard"
	ModeFast      = "fast"
	ModeUltrafast = "ultrafast"
	ModeUnknown   = "unknown"
)

type ServiceMode struct {
	ServiceMode string `json:"service_mode"`
	ServiceTier string `json:"service_tier,omitempty"`
	ModeSource  string `json:"mode_source"`
	ModeAssumed bool   `json:"mode_assumed"`
}

func ModeFromTier(tier, source string) ServiceMode {
	m := ServiceMode{ServiceMode: ModeUnknown, ServiceTier: tier, ModeSource: source, ModeAssumed: true}
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "fast", "priority":
		m.ServiceMode, m.ModeAssumed = ModeFast, false
	case "ultrafast":
		m.ServiceMode, m.ModeAssumed = ModeUltrafast, false
	case "default":
		m.ServiceMode, m.ModeAssumed = ModeStandard, false
	}
	return m
}

func (m ServiceMode) Normalized() ServiceMode {
	if !Accelerated(m.ServiceMode) && m.ServiceMode != ModeStandard {
		m.ServiceMode = ModeUnknown
	}
	if m.ModeSource == "" {
		m.ModeSource = "unavailable"
	}
	m.ModeAssumed = m.ServiceMode == ModeUnknown
	return m
}

// Accelerated says whether a mode is one of the sped up ones.
func Accelerated(mode string) bool { return mode == ModeFast || mode == ModeUltrafast }

// ModeUsage is usage by mode. Fast holds all that was sped up, of which
// Ultrafast is a part, and Regular everything else, of which Unknown is a part.
type ModeUsage struct {
	Regular   TokenUsage `json:"regular"`
	Fast      TokenUsage `json:"fast"`
	Ultrafast TokenUsage `json:"ultrafast"`
	Unknown   TokenUsage `json:"unknown"`
}

func (m *ModeUsage) Add(usage TokenUsage, mode string) {
	if Accelerated(mode) {
		m.Fast = m.Fast.Add(usage)
		if mode == ModeUltrafast {
			m.Ultrafast = m.Ultrafast.Add(usage)
		}
		return
	}
	m.Regular = m.Regular.Add(usage)
	if mode != ModeStandard {
		m.Unknown = m.Unknown.Add(usage)
	}
}

func (m *ModeUsage) Complete(total TokenUsage) { m.Regular = total.Sub(m.Fast) }

// Plus is both usages' modes together.
func (m ModeUsage) Plus(o ModeUsage) ModeUsage {
	return ModeUsage{Regular: m.Regular.Add(o.Regular), Fast: m.Fast.Add(o.Fast),
		Ultrafast: m.Ultrafast.Add(o.Ultrafast), Unknown: m.Unknown.Add(o.Unknown)}
}
