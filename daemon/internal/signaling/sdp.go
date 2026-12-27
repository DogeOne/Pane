package signaling

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"maps"
	"net/mail"
	"net/netip"
	"net/url"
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
	bundleOnly          bool
	bundleTag           string // First MID in this section's group, empty for independent media.
}

type sdpBinding struct {
	declared  pins           // The complete signed set, also required on candidates.
	effective pins           // The common set actually offered for DTLS.
	media     []mediaSection // Indexed by the original m-line order, including rejections.
	bundles   [][]int        // Media indices in each group's preference order.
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
	digits     = regexp.MustCompile("^[0-9]+$")
	repeatTime = regexp.MustCompile("^[1-9][0-9]*[dhms]?( [0-9]+[dhms]?){2,}$")
	zone       = regexp.MustCompile("^[1-9][0-9]{9,} -?[0-9]+[dhms]?( [1-9][0-9]{9,} -?[0-9]+[dhms]?)*$")
	phone      = regexp.MustCompile(`^(\+?[0-9][ 0-9-]+( *\([^()<>]+\))?|[^()<>]+<\+?[0-9][ 0-9-]+>)$`)
	uriChars   = regexp.MustCompile(`^([a-zA-Z0-9._~:/?#\[\]@!$&'()*+,;=-]|%[a-fA-F0-9]{2})+$`)
)

func validURI(value string) bool {
	// RFC 3986 URI references can be relative. net/url also accepts raw
	// spaces and malformed escapes in a query, so check the octets first.
	if !uriChars.MatchString(value) || strings.Count(value, "#") > 1 {
		return false
	}
	_, err := url.Parse(value)
	return err == nil
}

// RFC 8866 section 9. Free-form text (s= and i=) is covered by the line
// check. A repeat needs a positive interval, duration and at least one offset.
func validOptionalField(field byte, value string) bool {
	switch field {
	case 'u':
		return validURI(value)
	case 'e':
		_, err := mail.ParseAddress(value)
		return err == nil
	case 'p':
		return phone.MatchString(value)
	case 'b':
		kind, amount, ok := strings.Cut(value, ":")
		return ok && token.MatchString(kind) && digits.MatchString(amount)
	case 'r':
		return repeatTime.MatchString(value)
	case 'z':
		return zone.MatchString(value)
	case 'k':
		// Legacy key syntax only. Never use this field for key material.
		method, key, _ := strings.Cut(value, ":")
		switch method {
		case "prompt":
			return value == "prompt"
		case "clear":
			return key != ""
		case "base64":
			_, err := base64.StdEncoding.Strict().DecodeString(key)
			return key != "" && err == nil
		case "uri":
			return validURI(key)
		}
	}
	return false
}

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
	groups    [][]string // Session level only. Resolve MIDs after parsing the m-lines.
}

func (s *sdpScope) attribute(value string, all pins) error {
	name, arg, hasValue := strings.Cut(value, ":")
	if !token.MatchString(name) || hasValue && arg == "" {
		return ErrSDP
	}
	switch strings.ToLower(name) {
	case "group":
		if name != "group" || s.kind != "" {
			return ErrSDP
		}
		fields := strings.Split(arg, " ")
		for _, field := range fields {
			if !token.MatchString(field) {
				return ErrSDP
			}
		}
		if fields[0] == "BUNDLE" {
			if len(fields) < 2 {
				return ErrSDP
			}
			s.groups = append(s.groups, fields[1:])
		}
	case "bundle-only":
		if name != "bundle-only" || hasValue || s.kind == "" || s.bundleOnly || !s.rejected {
			return ErrSDP
		}
		s.bundleOnly = true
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

func checkSDP(sdp string, want pins, kind string) (*sdpBinding, error) {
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
		case 'u', 'e', 'p', 'b', 'r', 'z', 'k':
			if !validOptionalField(line[0], value) {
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
	return session.bindMedia(media, want, kind)
}

func (session *sdpScope) bindMedia(media []sdpScope, want pins, kind string) (*sdpBinding, error) {
	binding := &sdpBinding{declared: want}
	mids := make(map[string]int)
	for i, m := range media {
		if !session.connected && !m.connected {
			return nil, ErrSDP
		}
		// A section without a MID cannot be the target of a v1 candidate.
		if m.mid != "" {
			if _, exists := mids[m.mid]; exists {
				return nil, ErrSDP
			}
			mids[m.mid] = i
		}
		binding.media = append(binding.media, m.mediaSection)
	}
	if err := binding.bindGroups(session.groups, mids, kind == "offer"); err != nil {
		return nil, err
	}
	inherited := false
	for i, m := range binding.media {
		if m.rejected {
			continue
		}
		// RFC 8122 section 5: media pins replace session defaults. Our
		// session-level DTLS gate requires agreement across active media
		// (RFC 9429 section 5.2.1), never the union of unrelated pins.
		effective := media[i].pins
		if len(effective) == 0 {
			// The tag is itself checked as an active transport, including
			// its media override. Do not apply a different session default
			// to members that share it (RFC 9143 section 7.1.3).
			if m.bundleTag != "" && m.bundleTag != m.mid && (kind == "answer" || m.bundleOnly) {
				continue
			}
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

func (b *sdpBinding) bindGroups(groups [][]string, mids map[string]int, offer bool) error {
	for _, group := range groups {
		tag, ok := mids[group[0]]
		if !ok || b.media[tag].rejected {
			return ErrSDP
		}
		indices := make([]int, len(group))
		for j, mid := range group {
			i, ok := mids[mid]
			if !ok || b.media[i].bundleTag != "" {
				return ErrSDP
			}
			b.media[i].bundleTag = b.media[tag].mid
			// RFC 9143 sections 6 and 7.2. Only a grouped bundle-only
			// offer can negotiate a zero-port section. Answers cannot.
			if offer && b.media[i].bundleOnly {
				b.media[i].rejected = false
			}
			indices[j] = i
		}
		b.bundles = append(b.bundles, indices)
	}
	return nil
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
		if answer.bundleTag != "" && offer.bundleTag == "" {
			return false
		}
		if offer.bundleOnly && !answer.rejected && answer.bundleTag == "" {
			return false
		}
	}
	// RFC 9143 sections 7.3.1 and 7.4. An answer can keep a subset of
	// each group. Its tag must be the first retained nonzero-port MID in
	// offer preference order, which can differ from m-line order.
	for _, group := range o.bundles {
		var selected, expected string
		for _, i := range group {
			member := a.media[i]
			if member.rejected || member.bundleTag == "" {
				continue
			}
			if selected != "" && selected != member.bundleTag {
				return false
			}
			selected = member.bundleTag
			if expected == "" && !o.media[i].bundleOnly {
				expected = member.mid
			}
		}
		if selected != expected {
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
