// Package loudness measures tracks for ReplayGain with ffmpeg's ebur128 filter.
package loudness

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

const (
	Reference    = -18.0
	absoluteGate = -70.0
	relativeGate = -10.0
	offset       = -0.691
	perLU        = 10
)

type Blocks map[int]int

func (b Blocks) add(lufs float64) {
	if lufs > absoluteGate {
		b[int(math.Round(lufs*perLU))]++
	}
}

func energy(bin int) float64 { return math.Pow(10, (float64(bin)/perLU-offset)/10) }

func Pool(tracks ...Blocks) Blocks {
	out := Blocks{}
	for _, t := range tracks {
		for bin, n := range t {
			out[bin] += n
		}
	}
	return out
}

func (b Blocks) Integrated() (float64, bool) {
	mean := func(keep func(int) bool) (float64, bool) {
		sum, n := 0.0, 0
		for bin, c := range b {
			if keep(bin) {
				sum += energy(bin) * float64(c)
				n += c
			}
		}
		if n == 0 {
			return 0, false
		}
		return sum / float64(n), true
	}
	all, ok := mean(func(int) bool { return true })
	if !ok {
		return 0, false
	}
	gate := offset + 10*math.Log10(all) + relativeGate
	gated, ok := mean(func(bin int) bool { return float64(bin)/perLU > gate })
	if !ok {
		return 0, false
	}
	return offset + 10*math.Log10(gated), true
}

type Track struct {
	Blocks Blocks
	Peak   float64
}

func Analyze(ctx context.Context, ffmpeg, path string) (Track, error) {
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-nostats", "-v", "error", "-i", "file:"+path, "-map", "0:a:0",
		"-af", "ebur128=metadata=1:peak=sample,ametadata=mode=print:file=-", "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return Track{}, err
	}
	if err := cmd.Start(); err != nil {
		return Track{}, fmt.Errorf("ffmpeg: %w", err)
	}
	t, perr := parse(out)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return Track{}, ctx.Err()
		}
		line, _, _ := strings.Cut(stderr.String(), "\n")
		return Track{}, fmt.Errorf("ffmpeg: %w: %s", err, line)
	}
	return t, perr
}

func parse(r io.Reader) (Track, error) {
	t, frames := Track{Blocks: Blocks{}}, 0
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "lavfi.r128.M":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				frames++
				t.Blocks.add(f)
			}
		case "lavfi.r128.sample_peak":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				t.Peak = max(t.Peak, f)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return Track{}, err
	}
	if frames == 0 {
		return Track{}, errors.New("ffmpeg measured no audio")
	}
	return t, nil
}

func Gain(lufs float64) float64    { return Reference - lufs }
func FormatGain(db float64) string { return fmt.Sprintf("%+.2f dB", db) }
func FormatPeak(p float64) string  { return fmt.Sprintf("%.6f", p) }
