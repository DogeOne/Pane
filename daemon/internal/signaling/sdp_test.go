package signaling

import (
	"errors"
	"strings"
	"testing"

	"connect/daemon/internal/crypto"
)

func TestDTLSMediaOverrideAndSignedCoverage(t *testing.T) {
	f := setup(t)
	offer := f.offerContent()
	offer.SDP = sessionHeader + attr(f.offer) + dataMedia + attr(f.extra)
	// Both pins must be covered, even though only the second is effective.
	for _, pin := range []Fingerprint{f.offer, f.extra} {
		bad := offer
		bad.DTLSFingerprints = []Fingerprint{pin}
		reject(t, f.phone, f.pc, bad, ErrFingerprint)
	}
	o := send(t, f.phone, f.pc, offer)
	answer := f.answerContent(t, o)
	answer.SDP = sessionHeader + attr(f.answer) + dataMedia
	a := send(t, f.pc, f.phone, answer)
	check(t, f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.extraDER))
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER); !errors.Is(err, ErrFingerprint) {
		t.Fatal("the only transport overrode A with B, but A passed", err)
	}
	check(t, f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER))
	candidate := f.candidateContent(t, o, a)
	bad := candidate
	bad.DTLSFingerprints = []Fingerprint{f.extra}
	reject(t, f.phone, f.pc, bad, ErrFingerprint)
	send(t, f.phone, f.pc, candidate)
}

func TestDTLSRequiresCommonEffectivePinsAcrossMedia(t *testing.T) {
	f := setup(t)
	offer := f.offerContent()
	// One section inherits the session pin and the other overrides it.
	offer.SDP = sessionHeader + attr(f.offer) + dataMedia + audioMedia + attr(f.extra)
	reject(t, f.phone, f.pc, offer, ErrFingerprint)
	// Multiple alternatives are allowed when every section agrees.
	offer.SDP = sessionHeader + attr(f.offer) + attr(f.extra) + dataMedia + audioMedia + attr(f.extra) + attr(f.offer)
	o := send(t, f.phone, f.pc, offer)
	answer := f.answerContent(t, o)
	bad := answer
	bad.DTLSFingerprints = append(bad.DTLSFingerprints, f.extra)
	bad.SDP += attr(f.extra)
	reject(t, f.pc, f.phone, bad, ErrFingerprint)
	send(t, f.pc, f.phone, answer)
	check(t, f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER))
	check(t, f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.extraDER))
}

func TestMalformedSDPDoesNotConsumeNegotiation(t *testing.T) {
	f := setup(t)
	offer := f.offerContent()
	offer.DTLSFingerprints = []Fingerprint{f.offer}
	offer.SDP = sessionHeader + attr(f.offer) + dataMedia
	replace := func(from, to string) string { return strings.Replace(offer.SDP, from, to, 1) }
	invalid := []string{
		attr(f.offer), sessionHeader + attr(f.offer), offer.SDP + "m=\r\n", offer.SDP + "m=",
		replace("v=0", "v=1"), replace("s=-\r\n", ""), replace("s=-", "s="),
		replace("o=- 123 1 IN IP4 127.0.0.1", "o=-"), replace("o=- 123", "o=- nope"),
		replace("t=0 0\r\n", ""), replace("t=0 0", "t=0"), replace("t=0 0", "t=now later"),
		replace("c=IN IP4 0.0.0.0\r\n", ""), replace("c=IN IP4 0.0.0.0", "c=IN IP4"),
		replace("m=application 9", "m=application abc"), replace("m=application 9", "m=application 99999"),
		replace(" webrtc-datachannel", ""), replace("UDP/DTLS/SCTP", "UDP//SCTP"),
		replace("a=mid:data", "a=mid:"), replace("a=mid:data", "a=mid:two words"),
		offer.SDP + "a=mid:data\r\n", offer.SDP + dataMedia, offer.SDP + "s=late\r\n",
		offer.SDP + "a= fingerprint:sha-1 AA:BB\r\n", offer.SDP + "a=fingerprint:sha-256 AA\rmalformed\n",
		offer.SDP + "a=mid:another\x00mid\r\n",
	}
	for i, raw := range invalid {
		bad := offer
		bad.SDP = raw
		if _, err := f.pc.Verify("phone", wire(t, signed(t, f.phone, bad))); err == nil {
			t.Fatalf("malformed SDP %d accepted", i)
		}
		if seen, err := f.pc.db.Seen("phone", offer.Nonce, f.now); err != nil || seen {
			t.Fatalf("invalid offer consumed nonce %d: %v", i, err)
		}
	}
	// LF and session-level connection information work on the corrected offer.
	valid := replace("c=IN IP4 0.0.0.0\r\n", "")
	valid = strings.Replace(valid, "t=0 0", "c=IN IP6 ::\r\nt=0 0", 1)
	offer.SDP = strings.ReplaceAll(valid, "\r\n", "\n")
	o := send(t, f.phone, f.pc, offer)
	answer := f.answerContent(t, o)
	answer.SDP = sessionHeader + attr(f.answer) + dataMedia
	bad := answer
	bad.SDP += "m=\r\n"
	if _, err := f.phone.Verify("pc", wire(t, signed(t, f.pc, bad))); err == nil {
		t.Fatal("bad answer accepted")
	}
	if _, err := f.pc.Sign(bad); err == nil {
		t.Fatal("signed a malformed answer")
	}
	send(t, f.pc, f.phone, answer)
}

// Exercise both paths independently with the same nonce. Inbound validation
// sees a genuine signature even when the sender's service refuses to sign.
func rejectUnused(t *testing.T, from, to *Service, c Content, want error) {
	t.Helper()
	if _, err := from.Sign(c); !errors.Is(err, want) {
		t.Fatalf("outbound %s: got %v, want %v", c.Kind, err, want)
	}
	reject(t, from, to, c, want)
	for _, endpoint := range []*Service{from, to} {
		if seen, err := endpoint.db.Seen(c.SenderDeviceID, c.Nonce, endpoint.now()); err != nil || seen {
			t.Fatalf("%s recorded invalid %s nonce: seen=%t, err=%v", endpoint.db.LocalID(), c.Kind, seen, err)
		}
	}
}

func TestOptionalSDPFieldsBeforeNonce(t *testing.T) {
	f := setup(t)
	exchange := func(from, to *Service, c Content) SignedSignal {
		const options = "i=Test session\r\nu=https://example.org/a%20b\r\ne=User <user@example.org>\r\n" +
			"p=+1 555-0123 (User)\r\nb=AS:1024\r\nt=0 0\r\nr=7d 1h 0 25h\r\nz=3730928400 -1h 3749680800 0"
		c.SDP = strings.Replace(c.SDP, "t=0 0", options, 1)
		c.SDP = strings.Replace(c.SDP, "a=mid:data", "b=TIAS:64000\r\na=mid:data", 1)
		for _, tc := range [][2]string{
			{"b=AS:1024", "b=AS:bad"}, {"b=AS:1024", "b=:1024"}, {"b=AS:1024", "b=AS"},
			{"b=TIAS:64000", "b=TIAS:-1"}, {"b=TIAS:64000", "b=TIAS:1.5"},
			{"r=7d 1h 0 25h", "r=bad"}, {"r=7d 1h 0 25h", "r=0 1h 0"},
			{"r=7d 1h 0 25h", "r=7d 1h"}, {"r=7d 1h 0 25h", "r=7D 1h 0"},
			{"z=3730928400 -1h 3749680800 0", "z=3730928400"}, {"-1h", "+1h"},
			{"u=https://example.org/a%20b", "u=bad uri"}, {"%20", "%xx"},
			{"e=User <user@example.org>", "e=bad"}, {"p=+1 555-0123 (User)", "p=bad"},
			{"a=mid:data", "k=bad\r\na=mid:data"}, {"a=mid:data", "k=base64:?\r\na=mid:data"},
		} {
			bad := c
			bad.SDP = strings.Replace(c.SDP, tc[0], tc[1], 1)
			rejectUnused(t, from, to, bad, ErrSDP)
		}
		return send(t, from, to, c)
	}
	o := exchange(f.phone, f.pc, f.offerContent())
	exchange(f.pc, f.phone, f.answerContent(t, o))
	t.Log("b=AS:bad and r=bad left both ledgers unchanged, b=AS:1024 passed with the same offer and answer nonces")
}

func TestBundleNegotiation(t *testing.T) {
	const group = "a=group:BUNDLE data audio\r\n"
	zeroAudio := strings.Replace(audioMedia, "audio 9", "audio 0", 1)
	t.Run("bundle-only-offer", func(t *testing.T) {
		f := setup(t)
		offer := f.offerContent()
		offer.SDP = sessionHeader + group + attr(f.extra) + dataMedia + attr(f.offer) + zeroAudio + "a=bundle-only\r\n"
		o := send(t, f.phone, f.pc, offer)
		answer := f.answerContent(t, o)
		// The answer must either keep the bundle-only section in the group or reject it.
		rejectUnused(t, f.pc, f.phone, answer, ErrSession)
		answer.SDP = sessionHeader + group + dataMedia + attr(f.answer) + audioMedia
		a := send(t, f.pc, f.phone, answer)
		c := f.candidateContent(t, o, a)
		c.SDPMid, *c.SDPMLineIndex = "audio", 1
		send(t, f.phone, f.pc, c)
		check(t, f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER))
		if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.extraDER); !errors.Is(err, ErrFingerprint) {
			t.Fatal("bundle-only media inherited an overridden session pin", err)
		}
	})
	t.Run("bundle-tag-answer", func(t *testing.T) {
		f := setup(t)
		// The first MID in the group is the second m-line.
		const audioTag = "a=group:BUNDLE audio data\r\n"
		offer := f.offerContent()
		offer.SDP = sessionHeader + audioTag + dataMedia + attr(f.offer) + audioMedia + attr(f.offer)
		offer.DTLSFingerprints = []Fingerprint{f.offer}
		o := send(t, f.phone, f.pc, offer)
		answer := f.answerContent(t, o)
		answer.SDP = sessionHeader + audioTag + dataMedia + audioMedia + attr(f.answer)
		for _, sdp := range []string{
			sessionHeader + audioTag + dataMedia + attr(f.answer) + audioMedia,   // tag has no pin
			strings.Replace(answer.SDP, audioTag, "a=group:BUNDLE audio\r\n", 1), // independent data has no pin
			strings.Replace(answer.SDP, audioTag, "", 1),
			strings.Replace(answer.SDP, dataMedia, dataMedia+attr(f.extra), 1), // unsigned member pin
		} {
			bad := answer
			bad.SDP = sdp
			rejectUnused(t, f.pc, f.phone, bad, ErrFingerprint)
		}
		bad := answer
		bad.SDP = sessionHeader + group + attr(f.answer) + dataMedia + audioMedia
		rejectUnused(t, f.pc, f.phone, bad, ErrSession) // chose the wrong retained tag
		bad.SDP = sessionHeader + audioTag + dataMedia + attr(f.extra) + audioMedia + attr(f.answer)
		bad.DTLSFingerprints = []Fingerprint{f.answer, f.extra}
		rejectUnused(t, f.pc, f.phone, bad, ErrFingerprint) // signed but conflicting member
		a := send(t, f.pc, f.phone, answer)
		check(t, f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER))
		send(t, f.phone, f.pc, f.candidateContent(t, o, a))
	})
	t.Run("zero-port-answer", func(t *testing.T) {
		f := setup(t)
		offer := f.offerContent()
		offer.SDP = sessionHeader + group + attr(f.extra) + dataMedia + attr(f.offer) + zeroAudio + "a=bundle-only\r\n"
		o := send(t, f.phone, f.pc, offer)
		answer := f.answerContent(t, o)
		answer.SDP = sessionHeader + "a=group:BUNDLE data\r\n" + dataMedia + attr(f.answer) + zeroAudio
		a := send(t, f.pc, f.phone, answer)
		c := f.candidateContent(t, o, a)
		c.SDPMid, *c.SDPMLineIndex = "audio", 1
		rejectUnused(t, f.phone, f.pc, c, ErrCandidate)
	})
	for _, tc := range []struct{ name, groups, flag string }{
		{"zero-port-without-flag", group, ""},
		{"flag-outside-group", "a=group:BUNDLE data\r\n", "a=bundle-only\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			offer := f.offerContent()
			offer.SDP = sessionHeader + tc.groups + attr(f.extra) + dataMedia + attr(f.offer) + zeroAudio + tc.flag
			o := send(t, f.phone, f.pc, offer)
			answer := f.answerContent(t, o)
			answer.SDP = sessionHeader + group + attr(f.answer) + dataMedia + audioMedia
			rejectUnused(t, f.pc, f.phone, answer, ErrSession)
			answer.SDP = sessionHeader + "a=group:BUNDLE data\r\n" + attr(f.answer) + dataMedia + zeroAudio
			send(t, f.pc, f.phone, answer)
		})
	}
}

func TestBundleGroupIntegrityAndTagSelection(t *testing.T) {
	f := setup(t)
	const group = "a=group:BUNDLE data audio video\r\n"
	video := strings.ReplaceAll(audioMedia, "audio", "video")
	offer := f.offerContent()
	offer.SDP = sessionHeader + group + attr(f.offer) + dataMedia + audioMedia + video
	offer.DTLSFingerprints = []Fingerprint{f.offer}
	for _, replacement := range []string{
		"a=group:BUNDLE\r\n", "a=group:BUNDLE data absent\r\n", "a=group:BUNDLE data data\r\n",
		group + "a=group:BUNDLE audio video\r\n", group + "a=bundle-only\r\n",
	} {
		bad := offer
		bad.SDP = strings.Replace(offer.SDP, group, replacement, 1)
		rejectUnused(t, f.phone, f.pc, bad, ErrSDP)
	}
	bad := offer
	bad.SDP = strings.Replace(offer.SDP, "application 9", "application 0", 1)
	rejectUnused(t, f.phone, f.pc, bad, ErrSDP)
	bad.SDP = sessionHeader + group + dataMedia + attr(f.offer) + audioMedia + video
	rejectUnused(t, f.phone, f.pc, bad, ErrFingerprint) // normal offered sections still need pins

	o := send(t, f.phone, f.pc, offer)
	answer := f.answerContent(t, o)
	answer.SDP = sessionHeader + "a=group:BUNDLE data\r\na=group:BUNDLE audio video\r\n" + attr(f.answer) + dataMedia + audioMedia + video
	rejectUnused(t, f.pc, f.phone, answer, ErrSession) // split one group into two
	// Rejecting the suggested tag lets the next retained MID supply the
	// transport. Its media fingerprint overrides the signed session default.
	zeroData := strings.Replace(dataMedia, "application 9", "application 0", 1)
	answer.SDP = sessionHeader + "a=group:BUNDLE audio video\r\n" + attr(f.extra) + zeroData + audioMedia + attr(f.answer) + video
	rejectUnused(t, f.pc, f.phone, answer, ErrFingerprint)
	answer.DTLSFingerprints = []Fingerprint{f.answer, f.extra}
	send(t, f.pc, f.phone, answer)
	check(t, f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER))
	if err := f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.extraDER); !errors.Is(err, ErrFingerprint) {
		t.Fatal("a member used the overridden session pin", err)
	}
}

func TestAnswerCannotInventOrMergeBundles(t *testing.T) {
	for _, groups := range []string{"", "a=group:BUNDLE data\r\na=group:BUNDLE audio\r\n"} {
		f := setup(t)
		offer := f.offerContent()
		offer.SDP = strings.Replace(offer.SDP, sessionHeader, sessionHeader+groups, 1)
		o := send(t, f.phone, f.pc, offer)
		answer := f.answerContent(t, o)
		answer.SDP = sessionHeader + "a=group:BUNDLE data audio\r\n" + dataMedia + attr(f.answer) + audioMedia
		rejectUnused(t, f.pc, f.phone, answer, ErrSession)
		answer.SDP = sessionHeader + groups + dataMedia + attr(f.answer) + audioMedia + attr(f.answer)
		send(t, f.pc, f.phone, answer)
	}
}

func TestCandidateMustNameNegotiatedMIDAndIndex(t *testing.T) {
	f := setup(t)
	o := send(t, f.phone, f.pc, f.offerContent())
	answer := f.answerContent(t, o)
	for _, sdp := range []string{
		strings.Replace(answer.SDP, "a=mid:data", "a=mid:different", 1),
		strings.Replace(answer.SDP, audioMedia, "", 1),
		strings.Replace(answer.SDP, "m=audio", "m=video", 1),
		strings.Replace(answer.SDP, "UDP/DTLS/SCTP", "TCP/DTLS/SCTP", 1),
	} {
		bad := answer
		bad.SDP = sdp
		reject(t, f.pc, f.phone, bad, ErrSession)
	}
	a := send(t, f.pc, f.phone, answer)
	for _, from := range []*Service{f.phone, f.pc} {
		candidate := f.candidateContent(t, o, a)
		to := f.pc
		if from == f.pc {
			to = f.phone
			reverse(&candidate, f.answer)
		}
		for _, target := range []struct {
			mid   string
			index int64
		}{
			{"absent", 0}, {"data", 1}, {"audio", 0}, {"data", 2}, {"audio", crypto.MaxSafeInteger},
		} {
			bad := candidate
			bad.SDPMid, bad.SDPMLineIndex = target.mid, &target.index
			reject(t, from, to, bad, ErrCandidate)
			if _, err := from.Sign(bad); !errors.Is(err, ErrCandidate) {
				t.Fatal("signed invalid candidate target", err)
			}
		}
		*candidate.SDPMLineIndex = 1
		candidate.SDPMid = "audio"
		send(t, from, to, candidate)
	}
}

func TestCandidateCannotTargetRejectedMedia(t *testing.T) {
	f := setup(t)
	o := send(t, f.phone, f.pc, f.offerContent())
	answer := f.answerContent(t, o)
	answer.SDP = strings.Replace(answer.SDP, "m=audio 9", "m=audio 0", 1) + attr(f.extra)
	reject(t, f.pc, f.phone, answer, ErrFingerprint)
	answer.DTLSFingerprints = append(answer.DTLSFingerprints, f.extra)
	a := send(t, f.pc, f.phone, answer)
	check(t, f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER))
	if err := f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.extraDER); !errors.Is(err, ErrFingerprint) {
		t.Fatal("accepted the rejected section's pin", err)
	}
	bad := f.candidateContent(t, o, a)
	*bad.SDPMLineIndex = 1
	bad.SDPMid = "audio"
	reject(t, f.phone, f.pc, bad, ErrCandidate)
	reverse(&bad, f.answer)
	bad.DTLSFingerprints = answer.DTLSFingerprints
	reject(t, f.pc, f.phone, bad, ErrCandidate)
	send(t, f.phone, f.pc, f.candidateContent(t, o, a))
}

func TestCandidateCannotInventMissingMID(t *testing.T) {
	f := setup(t)
	offer := f.offerContent()
	offer.SDP = strings.Replace(offer.SDP, "a=mid:data\r\n", "", 1)
	o := send(t, f.phone, f.pc, offer)
	answer := f.answerContent(t, o)
	answer.SDP = strings.Replace(answer.SDP, "a=mid:data\r\n", "", 1)
	a := send(t, f.pc, f.phone, answer)
	candidate := f.candidateContent(t, o, a)
	reject(t, f.phone, f.pc, candidate, ErrCandidate)
	candidate.SDPMid = "0"
	reject(t, f.phone, f.pc, candidate, ErrCandidate)
}
