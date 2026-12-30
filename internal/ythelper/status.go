// Package ythelper watches whether YouTube tokens and signatures can still be made,
// and says so when they cannot. The interfaces call what makes them the YouTube helper.
package ythelper

import "time"

// Capability is one of the two things that the helper does.
type Capability string

const (
	Tokens     Capability = "tokens"
	Signatures Capability = "signatures"
)

// State is how one of the two is doing.
type State struct {
	Failing   bool      `json:"failing"`
	Reason    string    `json:"reason,omitempty"`   // of the last failure
	Since     time.Time `json:"since,omitzero"`     // when it began to fail
	NextCheck time.Time `json:"nextCheck,omitzero"` // when Moombox tries again by itself
}

// Status is how both are doing.
type Status struct {
	Tokens     State `json:"tokens"`
	Signatures State `json:"signatures"`
}

// Warning is what the interfaces and the webhooks warn of.
type Warning string

const (
	WarnNone       Warning = ""
	WarnTokens     Warning = "tokens"
	WarnSignatures Warning = "signatures"
	WarnBoth       Warning = "both"
)

// Warning is the one rule for which warning a status calls for. The dashboard has the
// same in youtubeHelperWarning, and web/tests/fixtures/youtube-helper-parity.json
// holds both to it.
func (s Status) Warning() Warning {
	switch {
	case s.Tokens.Failing && s.Signatures.Failing:
		return WarnBoth
	case s.Tokens.Failing:
		return WarnTokens
	case s.Signatures.Failing:
		return WarnSignatures
	}
	return WarnNone
}
