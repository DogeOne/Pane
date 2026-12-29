package media

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"pane/daemon/internal/files"
)

func TestSidecarTextEncodings(t *testing.T) {
	root := t.TempDir()
	e := New(nil, Config{TempRoot: root})
	a := audit{root: root}
	a.watch(e)
	defer a.check(t)
	const cue = "测试中文字幕"
	for format, text := range map[string]string{
		"srt": "1\r\n00:00:01,000 --> 00:00:03,500\r\n" + cue + "\r\n",
		"ass": "[Script Info]\nScriptType: v4.00+\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.50,Default,,0,0,0,," + cue + "\n",
		"ssa": "[Script Info]\nScriptType: v4.00\n[Events]\nFormat: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: Marked=0,0:00:01.00,0:00:03.50,Default,,0,0,0,," + cue + "\n",
		"vtt": "WEBVTT Chinese captions\n\n00:01.000 --> 00:03.500\n" + cue + "\n",
	} {
		for name, codec := range map[string]encoding.Encoding{
			"UTF8": unicode.UTF8, "UTF8-BOM": unicode.UTF8BOM,
			"UTF16LE": unicode.UTF16(unicode.LittleEndian, unicode.UseBOM),
			"UTF16BE": unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
			"GBK":     simplifiedchinese.GBK, "GB18030": simplifiedchinese.GB18030,
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				in, err := codec.NewEncoder().Bytes([]byte(text))
				must(t, err)
				got, err := e.SidecarVTT(t.Context(), format, bytes.NewReader(in))
				must(t, err)
				if !bytes.HasPrefix(got, []byte("WEBVTT")) || !bytes.Contains(got, []byte(cue)) || !bytes.Contains(got, []byte("00:01.000 --> 00:03.500")) {
					t.Fatalf("invalid WebVTT %q", got)
				}
				if format == "vtt" && string(got) != text {
					t.Fatal("modified original WebVTT")
				}
			})
		}
	}
}

func TestSidecarRejectsMalformedOrOversizedText(t *testing.T) {
	e := New(nil, Config{})
	for _, text := range []string{"WEBVTTextra\n", "", "WEBVTT --> bad\n", "WEBVTT\n\x00", "\xff\xfe\x00", "\xef\xbb\xbfWEBVTT\n\xff", "WEBVTT\n\xff"} {
		if _, err := e.SidecarVTT(t.Context(), "vtt", strings.NewReader(text)); !errors.Is(err, ErrMedia) {
			t.Fatal(text, err)
		}
	}
	if _, err := e.SidecarVTT(t.Context(), "txt", strings.NewReader("WEBVTT\n")); err != ErrMedia {
		t.Fatal(err)
	}
	if _, err := e.SidecarVTT(t.Context(), "srt", bytes.NewReader(make([]byte, files.MaxSidecarBytes+1))); err != ErrLimit {
		t.Fatal(err)
	}
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("WEBVTT\n\n" + strings.Repeat("中", files.MaxSidecarBytes/3)))
	must(t, err)
	if _, err := e.SidecarVTT(t.Context(), "vtt", bytes.NewReader(gbk)); err != ErrLimit {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.SidecarVTT(ctx, "srt", strings.NewReader("1\n")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
