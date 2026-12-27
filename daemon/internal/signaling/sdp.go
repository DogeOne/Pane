package signaling

import (
	"crypto/sha256"
	"errors"
	"maps"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"connect/daemon/internal/crypto"
)

var ErrFingerprint = errors.New("missing, unsupported or mismatched DTLS fingerprint")
var ErrCandidate = errors.New("invalid or relay ICE candidate")
var ErrSDP = errors.New("invalid SDP session or media description")

type Fingerprint struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

type pins map[string]bool

func declared(values []Fingerprint) (pins, error) {
	if len(values) == 0 {
		return nil, ErrFingerprint
	}
	result := make(pins)
	for _, v := range values {
		if v.Algorithm != "sha-256" || !crypto.ValidDigest(v.Value) || result[v.Value] {
			return nil, ErrFingerprint
		}
		result[v.Value] = true
	}
	return result, nil
}

func fingerprint(attribute string) (string, error) {
	algorithm, value, ok := strings.Cut(attribute, " ")
	if !ok || len(algorithm) != len("sha-256") || !strings.EqualFold(algorithm, "sha-256") || len(value) != 3*sha256.Size-1 {
		return "", ErrFingerprint
	}
	octets := strings.Split(value, ":")
	if len(octets) != sha256.Size {
		return "", ErrFingerprint
	}
	for _, octet := range octets {
		if len(octet) != 2 {
			return "", ErrFingerprint
		}
	}
	pin := strings.ToLower(strings.Join(octets, ""))
	if !crypto.ValidDigest(pin) {
		return "", ErrFingerprint
	}
	return pin, nil
}

type mediaSection struct {
	kind, protocol, mid string
	rejected            bool
}

type sdpBinding struct {
	declared  pins           // The complete signed set, also required on candidates.
	effective pins           // The common set actually offered for DTLS.
	media     []mediaSection // Indexed by the original m-line order, including rejections.
}

// RFC 8866 sections 5 and 9 specify the field order. Connect requires at
// least one media description. The WebRTC stack handles codec and ICE
// negotiation separately from these structural and authentication checks.
var (
	fieldOrder = regexp.MustCompile(`^vosi?u?e*p*c?b*(t(r+z?)?)+k?a*(mi?c*b*k?a*)+$`)
	token      = regexp.MustCompile(`^[a-zA-Z0-9!#$%&'*+.^_\x60{|}~-]+$`)
	origin     = regexp.MustCompile(`^[^\x00-\x20\x7f]+ [0-9]+ [0-9]+ (.+)$`)
	timing     = regexp.MustCompile(`^(0|[1-9][0-9]{9,}) (0|[1-9][0-9]{9,})$`)
	hostname   = regexp.MustCompile(`^[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*\.?$`)
)

func validAddress(value string) bool {
	fields := strings.Split(value, " ")
	if len(fields) != 3 || fields[0] != "IN" || (fields[1] != "IP4" && fields[1] != "IP6") {
		return false
	}
	address, err := netip.ParseAddr(fields[2])
	if err == nil {
		return address.Zone() == "" && address.Is4() == (fields[1] == "IP4")
	}
	// Accept a DNS name without performing resolution.
	return len(fields[2]) >= 4 && strings.Trim(fields[2], "0123456789.") != "" && hostname.MatchString(fields[2])
}

func parseMedia(value string) (mediaSection, error) {
	fields := strings.Split(value, " ")
	if len(fields) < 4 || !token.MatchString(fields[0]) {
		return mediaSection{}, ErrSDP
	}
	port, count, ranged := strings.Cut(fields[1], "/")
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return mediaSection{}, ErrSDP
	}
	if ranged {
		n, err := strconv.ParseUint(count, 10, 16)
		if err != nil || n == 0 || count[0] == '0' || p+n-1 > 65535 {
			return mediaSection{}, ErrSDP
		}
	}
	for part := range strings.SplitSeq(fields[2], "/") {
		if !token.MatchString(part) {
			return mediaSection{}, ErrSDP
		}
	}
	for _, format := range fields[3:] {
		if !token.MatchString(format) {
			return mediaSection{}, ErrSDP
		}
	}
	return mediaSection{kind: strings.Clone(fields[0]), protocol: strings.Clone(fields[2]), rejected: p == 0}, nil
}

type sdpScope struct {
	mediaSection
	connected bool
	pins      pins
}

func (s *sdpScope) attribute(value string, all pins) error {
	name, arg, hasValue := strings.Cut(value, ":")
	if !token.MatchString(name) || hasValue && arg == "" {
		return ErrSDP
	}
	switch strings.ToLower(name) {
	case "mid":
		if name != "mid" || s.kind == "" || s.mid != "" || !token.MatchString(arg) {
			return ErrSDP
		}
		s.mid = strings.Clone(arg)
	case "fingerprint":
		if name != "fingerprint" {
			return ErrFingerprint
		}
		fp, err := fingerprint(arg)
		if err != nil {
			return err
		}
		if s.pins == nil {
			s.pins = make(pins)
		}
		s.pins[fp], all[fp] = true, true
	case "candidate":
		if name != "candidate" || s.kind == "" || !validCandidate(value) {
			return ErrCandidate
		}
	}
	return nil
}

func checkSDP(sdp string, want pins) (*sdpBinding, error) {
	var session sdpScope
	var media []sdpScope
	current := &session
	all := make(pins)
	var order strings.Builder
	lines := strings.TrimSuffix(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n")
	for line := range strings.SplitSeq(lines, "\n") {
		if len(line) < 3 || line[1] != '=' || strings.ContainsAny(line, "\x00\r\v\f") {
			return nil, ErrSDP
		}
		order.WriteByte(line[0])
		value := line[2:]
		switch line[0] {
		case 'v':
			if value != "0" {
				return nil, ErrSDP
			}
		case 'o':
			m := origin.FindStringSubmatch(value)
			if m == nil || !validAddress(m[1]) {
				return nil, ErrSDP
			}
		case 'c':
			if !validAddress(value) {
				return nil, ErrSDP
			}
			current.connected = true
		case 't':
			if !timing.MatchString(value) {
				return nil, ErrSDP
			}
		case 'm':
			m, err := parseMedia(value)
			if err != nil {
				return nil, err
			}
			media = append(media, sdpScope{mediaSection: m})
			current = &media[len(media)-1]
		case 'a':
			if err := current.attribute(value, all); err != nil {
				return nil, err
			}
		}
	}
	if !fieldOrder.MatchString(order.String()) {
		return nil, ErrSDP
	}
	if !maps.Equal(all, want) {
		return nil, ErrFingerprint
	}
	binding := &sdpBinding{declared: want}
	mids := make(map[string]bool)
	inherited := false
	for _, m := range media {
		if (!session.connected && !m.connected) || mids[m.mid] {
			return nil, ErrSDP
		}
		// A section without a MID cannot be the target of a v1 candidate.
		if m.mid != "" {
			mids[m.mid] = true
		}
		binding.media = append(binding.media, m.mediaSection)
		if m.rejected {
			continue
		}
		// RFC 8122 section 5: media pins replace session defaults. Our
		// session-level DTLS gate requires agreement across active media
		// (RFC 9429 section 5.2.1), never the union of unrelated pins.
		effective := m.pins
		if len(effective) == 0 {
			// Compare the shared default only once, even with many m-lines.
			if inherited {
				continue
			}
			inherited = true
			effective = session.pins
		}
		if len(effective) == 0 || binding.effective != nil && !maps.Equal(binding.effective, effective) {
			return nil, ErrFingerprint
		}
		binding.effective = effective
	}
	if len(binding.effective) == 0 {
		return nil, ErrFingerprint
	}
	return binding, nil
}

// Matching m-lines preserve the negotiated indices. The answer can reject
// a section but cannot activate one that the offer already rejected.
func (a *sdpBinding) answers(o *sdpBinding) bool {
	if len(a.media) != len(o.media) {
		return false
	}
	for i, answer := range a.media {
		offer := o.media[i]
		if answer.mid != offer.mid || answer.kind != offer.kind || answer.protocol != offer.protocol || (offer.rejected && !answer.rejected) {
			return false
		}
	}
	return true
}

func (b *sdpBinding) acceptsCandidate(mid string, index int64) bool {
	return mid != "" && index >= 0 && index < int64(len(b.media)) && !b.media[index].rejected && b.media[index].mid == mid
}

func validCandidate(candidate string) bool {
	if strings.ContainsAny(candidate, "\r\n\x00") {
		return false
	}
	fields := strings.Fields(strings.ToLower(candidate))
	if len(fields) < 8 || !strings.HasPrefix(fields[0], "candidate:") || fields[0] == "candidate:" || fields[6] != "typ" {
		return false
	}
	for _, field := range fields[8:] {
		if field == "typ" {
			return false
		}
	}
	switch fields[7] {
	case "host", "srflx", "prflx":
		return true
	}
	return false
}
