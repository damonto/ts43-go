package ts43

import (
	"errors"
	"strings"
)

// ErrSIMChanged indicates that the authentication channel reports a different subscription.
var ErrSIMChanged = errors.New("authentication channel does not match the requested SIM")

type Identity struct {
	ICCID        string
	IMSI         string
	MCC          string
	MNC          string
	GID1         string
	GID2         string
	SPN          string
	PreferredAPN string
}

func mccMNC(i Identity) string {
	return i.MCC + i.MNC
}

func (i Identity) sameSubscription(current Identity) bool {
	return i.IMSI != "" && i.IMSI == current.IMSI && (i.ICCID == "" || i.ICCID == current.ICCID)
}

func bestCarrierMatches[T any](records []T, score func(T) (int, bool)) []T {
	var matches []T
	best := -1
	for _, record := range records {
		value, ok := score(record)
		if !ok || value < best {
			continue
		}
		if value > best {
			matches = matches[:0]
			best = value
		}
		matches = append(matches, record)
	}
	return matches
}

type carrierMatch struct {
	MCCMNC             string
	PreferredAPN       *string
	GID1               *string
	GID2               *string
	SPN                *string
	IMSIPrefixXPattern *string
}

func (m carrierMatch) score(identity Identity) (int, bool) {
	if m.MCCMNC != mccMNC(identity) {
		return 0, false
	}

	score := 0
	if m.GID1 != nil {
		if !strings.EqualFold(*m.GID1, identity.GID1) {
			return 0, false
		}
		score++
	}
	if m.GID2 != nil {
		if !strings.EqualFold(*m.GID2, identity.GID2) {
			return 0, false
		}
		score++
	}
	if m.SPN != nil {
		if *m.SPN != identity.SPN {
			return 0, false
		}
		score++
	}
	if m.IMSIPrefixXPattern != nil {
		if !matchIMSIPrefixXPattern(*m.IMSIPrefixXPattern, identity.IMSI) {
			return 0, false
		}
		score++
	}
	return score, true
}

func matchIMSIPrefixXPattern(pattern, imsi string) bool {
	if pattern == "" {
		return imsi == ""
	}
	if len(pattern) > len(imsi) {
		return false
	}
	for i := range pattern {
		if pattern[i] == 'x' || pattern[i] == 'X' {
			continue
		}
		if pattern[i] != imsi[i] {
			return false
		}
	}
	return true
}

// googleScore follows Android CarrierResolver's carrier-ID rules. WFC carrier
// settings retain their own exact-match semantics.
func (m carrierMatch) googleScore(identity Identity) (int, bool) {
	if m.MCCMNC != mccMNC(identity) {
		return 0, false
	}
	score := 0
	for _, field := range []struct {
		want   *string
		got    string
		weight int
		prefix bool
	}{
		{m.GID1, identity.GID1, 32, true},
		{m.GID2, identity.GID2, 16, true},
		{m.SPN, identity.SPN, 2, false},
		{m.PreferredAPN, identity.PreferredAPN, 1, false},
	} {
		if field.want == nil {
			continue
		}
		got := field.got
		if field.prefix {
			if len(got) < len(*field.want) {
				return 0, false
			}
			got = got[:len(*field.want)]
		}
		if !strings.EqualFold(*field.want, got) {
			return 0, false
		}
		score += field.weight
	}
	if m.IMSIPrefixXPattern != nil {
		if !matchIMSIPrefixXPattern(*m.IMSIPrefixXPattern, identity.IMSI) {
			return 0, false
		}
		score += 128
	}
	return score, true
}
