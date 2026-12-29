package session

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

func TestAudioLimits(t *testing.T) {
	for _, b := range [][]byte{nil, []byte("text"), make([]byte, maxAttachment+1)} {
		if _, err := PrepareAudio(t.Context(), b); err == nil {
			t.Fatal("invalid media")
		}
	}
	var out audioOutput
	if _, err := out.Write(make([]byte, maxAttachment)); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Write([]byte("x")); err == nil {
		t.Fatal("output overflow")
	}
}

// The image test mounts synthetic fixtures, never a real session.
func TestPackagedAudio(t *testing.T) {
	if os.Getenv("CONNECTOR_AUDIO_TEST") != "1" {
		t.Skip("requires the connector image")
	}
	// Complete box framing, but no decodable media. This must leave the queue.
	bad := []byte("\x00\x00\x00\x0cftypabcd\x00\x00\x00\x08moov\x00\x00\x00\x08mdat")
	if _, err := PrepareAudio(t.Context(), bad); !completeMP4(bad) || !errors.Is(err, store.ErrInvalidAudio) {
		t.Fatal("expected terminal decode error", err)
	}
	for _, name := range []string{"short.ogg", "note.ogg", "ordinary.mp4", "small.mp4", "broken.ogg", "short.ogg"} {
		b, err := os.ReadFile("/samples/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if partial, err := PrepareAudio(t.Context(), b[:len(b)/2]); err == nil || len(partial) != 0 {
			t.Errorf("accepted truncated %s", name)
		}
		out, err := PrepareAudio(t.Context(), b)
		if name == "broken.ogg" {
			if err == nil || len(out) != 0 {
				t.Fatal("accepted broken clip")
			}
			continue
		}
		if err != nil || len(out) < 1024 || !bytes.Equal(out[4:8], []byte("ftyp")) {
			t.Fatal(name, err)
		}
		t.Log(name, len(out))
	}
}

// Real WhatsApp voice notes end without the flag that marks the last page.
func TestOggNeedsWholePagesOnly(t *testing.T) {
	page := func(flags byte) string {
		return "OggS\x00" + string([]byte{flags}) + strings.Repeat("\x00", 20) + "\x01\x02ab"
	}
	real := page(2) + page(0) + page(0)
	for input, want := range map[string]bool{
		real: true, real + page(4): true,
		real[:len(real)-1]: false, real + "x": false, page(2): false, "": false,
	} {
		if completeOgg([]byte(input)) != want {
			t.Fatalf("%q", input)
		}
	}
}
