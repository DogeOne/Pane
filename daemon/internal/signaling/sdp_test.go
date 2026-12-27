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
