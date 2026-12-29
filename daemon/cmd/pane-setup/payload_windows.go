package main

import (
	"archive/zip"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

var payloadNames = []string{"Pane.exe", "paned.exe", "panectl.exe", "pane-signal.exe", "README.md", "README_EN.md", "SIGNALING-SELF-HOST.md"}

const (
	ffmpegExe     = "ffmpeg/bin/ffmpeg.exe"
	ffprobeExe    = "ffmpeg/bin/ffprobe.exe"
	ffmpegLicense = "ffmpeg/LICENSE"
)

var ffmpegNames = []string{ffmpegExe, ffprobeExe, ffmpegLicense}

type setupPayload struct {
	*os.File
	peEnd int64
	files []*zip.File
}

// Section offsets and sizes are on-disk values. The certificate table is
// outside the sections, so refuse to silently strip it from a signed build.
func pePrefixSize(r io.ReaderAt, size int64) (int64, error) {
	var magic [2]byte
	if _, err := r.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "MZ" {
		return 0, errors.New("missing setup executable header")
	}
	exe, err := pe.NewFile(r)
	if err != nil {
		return 0, fmt.Errorf("invalid setup PE: %w", err)
	}
	defer exe.Close()
	if exe.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || exe.Characteristics&pe.IMAGE_FILE_DLL != 0 {
		return 0, errors.New("expected a PE executable")
	}
	var cert pe.DataDirectory
	switch h := exe.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		cert = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
	case *pe.OptionalHeader32:
		cert = h.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY]
	default:
		return 0, errors.New("missing PE optional header")
	}
	if cert != (pe.DataDirectory{}) {
		return 0, errors.New("signed setup executables are unsupported")
	}
	var end int64
	for _, sec := range exe.Sections {
		end = max(end, int64(sec.Offset)+int64(sec.Size))
	}
	if end <= 0 || end > size {
		return 0, errors.New("invalid setup PE section bounds")
	}
	return end, nil
}

func openPayload(self string) (*setupPayload, error) {
	f, err := os.Open(self)
	if err != nil {
		return nil, err
	}
	p, err := readPayload(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return p, nil
}

func readPayload(f *os.File) (*setupPayload, error) {
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	end, err := pePrefixSize(f, stat.Size())
	if err != nil {
		return nil, err
	}
	// archive/zip accounts for the PE prefix when resolving directory offsets.
	// It also tolerates trailing junk, so check both overlay boundaries.
	z, err := zip.NewReader(f, stat.Size())
	if err != nil {
		return nil, fmt.Errorf("missing or invalid release payload: %w", err)
	}
	var sig [4]byte
	if _, err := f.ReadAt(sig[:], end); err != nil || string(sig[:]) != "PK\x03\x04" {
		return nil, errors.New("missing ZIP after setup PE")
	}
	if _, err := f.ReadAt(sig[:], stat.Size()-22-int64(len(z.Comment))); err != nil || string(sig[:]) != "PK\x05\x06" {
		return nil, errors.New("invalid release ZIP ending")
	}
	if err := validatePayload(z.File); err != nil {
		return nil, err
	}
	for _, entry := range z.File {
		offset, err := entry.DataOffset()
		if err != nil || offset < end || offset > stat.Size() || entry.CompressedSize64 > uint64(stat.Size()-offset) {
			return nil, fmt.Errorf("invalid payload offset for %q", entry.Name)
		}
	}
	return &setupPayload{File: f, peEnd: end, files: z.File}, nil
}

func validatePayload(files []*zip.File) error {
	seen := map[string]bool{}
	for _, f := range files {
		// Match the original ZIP spelling, before Windows path normalization.
		if (!slices.Contains(payloadNames, f.Name) && !slices.Contains(ffmpegNames, f.Name)) ||
			seen[f.Name] || !f.Mode().IsRegular() || f.UncompressedSize64 == 0 || f.UncompressedSize64 > 512<<20 {
			return fmt.Errorf("invalid payload entry %q", f.Name)
		}
		seen[f.Name] = true
	}
	for _, name := range payloadNames {
		if !seen[name] {
			return fmt.Errorf("missing payload entry %q", name)
		}
	}
	if len(seen) > len(payloadNames) && !hasBundledFFmpeg(files) {
		return errors.New("incomplete FFmpeg bundle")
	}
	return nil
}

func hasBundledFFmpeg(files []*zip.File) bool {
	var encoder, probe bool
	for _, f := range files {
		encoder = encoder || f.Name == ffmpegExe
		probe = probe || f.Name == ffprobeExe
	}
	return encoder && probe
}
