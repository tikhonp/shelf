package tagio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"strings"
)

func flacAudio(r io.ReaderAt, size int64) (start, end int64, err error) {
	var off int64
	var head [10]byte
	for {
		if _, err := r.ReadAt(head[:], off); err != nil {
			return 0, 0, fmt.Errorf("flac header: %w", err)
		}
		if string(head[:3]) != "ID3" {
			break
		}
		n := int64(head[6]&0x7f)<<21 | int64(head[7]&0x7f)<<14 | int64(head[8]&0x7f)<<7 | int64(head[9]&0x7f)
		off += 10 + n
		if head[5]&0x10 != 0 {
			off += 10
		}
	}
	if string(head[:4]) != "fLaC" {
		return 0, 0, errors.New("flac header: no fLaC marker")
	}
	off += 4
	for {
		var b [4]byte
		if _, err := r.ReadAt(b[:], off); err != nil {
			return 0, 0, fmt.Errorf("flac metadata: %w", err)
		}
		off += 4 + (int64(b[1])<<16 | int64(b[2])<<8 | int64(b[3]))
		if b[0]&0x80 != 0 {
			break
		}
		if off > size {
			return 0, 0, errors.New("flac metadata runs past the end")
		}
	}
	end = size
	if size-off >= 128 {
		var tag [3]byte
		if _, err := r.ReadAt(tag[:], size-128); err == nil && string(tag[:]) == "TAG" {
			end = size - 128
		}
	}
	if off > end {
		return 0, 0, errors.New("flac metadata runs past the end")
	}
	return off, end, nil
}

func flacHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	start, end, err := flacAudio(f, st.Size())
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, start, end-start)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type rangeHash struct {
	h          hash.Hash
	start, end int64
	off        int64
}

func (r *rangeHash) Write(p []byte) (int, error) {
	lo, hi := r.off, r.off+int64(len(p))
	if a, b := max(lo, r.start), min(hi, r.end); a < b {
		r.h.Write(p[a-lo : b-lo])
	}
	r.off = hi
	return len(p), nil
}

func (r *rangeHash) sum() string { return hex.EncodeToString(r.h.Sum(nil)) }

func ffmpegHash(ctx context.Context, ffmpeg, path string) (string, error) {
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", "file:"+path,
		"-map", "0:a:0", "-c", "copy", "-f", "hash", "-hash", "sha256", "-")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("ffmpeg hash %s: %w", path, ctx.Err())
		}
		line, _, _ := strings.Cut(stderr.String(), "\n")
		return "", fmt.Errorf("ffmpeg hash %s: %w: %s", path, err, strings.TrimRight(line, "\r"))
	}
	sum, ok := strings.CutPrefix(strings.TrimSpace(out.String()), "SHA256=")
	if !ok || len(sum) != 64 {
		line, _, _ := strings.Cut(out.String(), "\n")
		return "", fmt.Errorf("ffmpeg hash %s: unexpected output %q", path, strings.TrimRight(line, "\r"))
	}
	return sum, nil
}

func AudioHash(ctx context.Context, ffmpeg, path string) (string, error) {
	if FormatOf(path).flac {
		return flacHash(path)
	}
	return ffmpegHash(ctx, ffmpeg, path)
}
