package media

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func videoSpan(moof []byte) (int64, int64, error) {
	return fragmentSpan(moof, map[uint32]trackTime{1: {video: true, scale: 90000}}, true)
}

func TestTerminalMDAT(t *testing.T) {
	header := []byte{0, 0, 0, 0, 'm', 'd', 'a', 't'}
	moof := []byte{0, 0, 0, 9, 'm', 'o', 'o', 'f', 1}
	want := append(append(moof, header...), 2, 3, 4)
	raw, _, data, err := pair(bytes.NewReader(want), "moof", "mdat")
	if err != nil || !bytes.Equal(want, raw) || !bytes.Equal(data, []byte{2, 3, 4}) {
		t.Fatal("terminal mdat", err)
	}
	if _, _, _, err = readBox(bytes.NewReader(want[len(moof):]), 10, true); err == nil {
		t.Fatal("exceeded budget")
	}
	if _, _, _, err = box(bytes.NewReader(want[len(moof):]), 11); err == nil {
		t.Fatal("nested size zero")
	}
	if _, _, _, err = readBox(bytes.NewReader(header), 11, true); err == nil {
		t.Fatal("empty payload")
	}
	if _, _, _, err = readBox(bytes.NewReader([]byte{0, 0, 0, 0, 'm', 'o', 'o', 'f', 1}), 11, true); err == nil {
		t.Fatal("size-zero moof")
	}
}

func TestMP4Boundaries(t *testing.T) {
	// Include a false box header inside a 64-bit-sized mdat. Only the
	// declared length determines the cut, regardless of payload contents.
	m := []byte{0, 0, 0, 9, 'm', 'o', 'o', 'f', 0}
	d := []byte{0, 0, 0, 1, 'm', 'd', 'a', 't', 0, 0, 0, 0, 0, 0, 0, 25}
	d = append(d, m...)
	whole := append(m, d...)
	r := bytes.NewReader(append(whole, m...))
	frame, _, payload, err := pair(r, "moof", "mdat")
	if err != nil || !bytes.Equal(frame, whole) || !bytes.Equal(payload, m) || r.Len() != len(m) {
		t.Fatal("box split")
	}
	for _, bad := range [][]byte{whole[:len(whole)-1], m[:3], append(m, m...), append(m, []byte{0, 0, 0, 0, 'm', 'd', 'a', 't'}...),
		append(m, []byte{255, 255, 255, 255, 'm', 'd', 'a', 't'}...)} {
		if _, _, _, err := pair(bytes.NewReader(bad), "moof", "mdat"); err == nil {
			t.Fatal("accepted truncated or malformed fragment")
		}
	}
	for i := 0; i < len(whole); i++ {
		if _, _, err := videoSpan(whole[:i]); err == nil {
			t.Fatal("accepted missing video timing")
		}
	}
}

func TestSampleDurations(t *testing.T) {
	makeBox := func(name string, body []byte) []byte {
		data := binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))
		return append(append(data, name...), body...)
	}
	words := func(numbers ...uint32) []byte {
		var data []byte
		for _, v := range numbers {
			data = be.AppendUint32(data, v)
		}
		return data
	}
	base := append(makeBox("tfhd", words(8, 1, 3000)), makeBox("tfdt", words(1<<24, 0, 90000))...)
	for _, run := range [][]byte{words(0, 3), words(0x100, 2, 3000, 6000)} {
		traf := append(base, makeBox("trun", run)...)
		first, end, err := videoSpan(makeBox("traf", traf))
		if err != nil || first != 1000 || end != 1100 {
			t.Fatalf("span: %d..%d %v", first, end, err)
		}
	}
	for _, run := range [][]byte{words(0, 0), words(0x100, 2, 3000), words(0x800, 1, 3000), words(0, 0xffffffff)} {
		traf := append(base, makeBox("trun", run)...)
		if _, _, err := videoSpan(makeBox("traf", traf)); err == nil {
			t.Fatal("malformed timing accepted")
		}
	}
}
