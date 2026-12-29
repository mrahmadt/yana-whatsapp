package session

import (
	"bytes"
	"context"
	"encoding/binary"
	"os/exec"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

var converter = make(chan struct{}, 1)

type audioOutput struct{ data bytes.Buffer }

func (o *audioOutput) Write(p []byte) (int, error) {
	if len(p) > maxAttachment-o.data.Len() {
		return 0, errAttachment
	}
	return o.data.Write(p)
}

// PrepareAudio accepts only downloaded bytes. The service worker must check
// consent and source eligibility separately. This is not an assistant tool.
func PrepareAudio(ctx context.Context, input []byte) ([]byte, error) {
	if len(input) < 12 || len(input) > maxAttachment {
		return nil, errAttachment
	}
	var format string
	switch {
	case string(input[:4]) == "OggS" && completeOgg(input):
		format = "ogg"
	case string(input[4:8]) == "ftyp" && completeMP4(input):
		format = "mov"
	default:
		return nil, errAttachment
	}
	select {
	case converter <- struct{}{}:
		defer func() { <-converter }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var output audioOutput
	cmd := exec.CommandContext(ctx, "/usr/local/bin/prepare-audio", format)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil || output.data.Len() == 0 {
		// The pinned Linux FFmpeg returns the low byte of AVERROR_INVALIDDATA
		// or AVERROR_EOF for malformed input. Keep helper setup failures
		// (70/71), signals and timeouts retryable.
		if exit, ok := err.(*exec.ExitError); ok && ctx.Err() == nil {
			switch exit.ExitCode() {
			case 183, 187:
				return nil, store.ErrInvalidAudio
			}
		}
		return nil, errAttachment
	}
	return output.data.Bytes(), nil
}

// FFmpeg accepts premature EOF. In addition to checking the download length,
// require whole Ogg pages or complete, explicitly sized MP4 boxes. WhatsApp's
// own recordings do not mark their last Ogg page.
func completeOgg(b []byte) bool {
	pages := 0
	for len(b) >= 27 && string(b[:4]) == "OggS" {
		header := 27 + int(b[26])
		if header > len(b) {
			return false
		}
		size := header
		for _, n := range b[27:header] {
			size += int(n)
		}
		if size > len(b) {
			return false
		}
		b = b[size:]
		pages++
	}
	return len(b) == 0 && pages > 1
}

func completeMP4(b []byte) bool {
	var index, media, fragmented bool
	for len(b) >= 8 {
		size := binary.BigEndian.Uint32(b)
		if size < 8 || size > uint32(len(b)) {
			return false
		}
		switch string(b[4:8]) {
		case "moov":
			index = true
		case "mdat":
			media = true
		case "moof":
			fragmented = true
		case "mfra":
			fragmented = false
		}
		b = b[size:]
	}
	return len(b) == 0 && index && media && !fragmented
}
