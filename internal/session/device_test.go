package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"
)

func TestDeviceReopensAndRefusesIdentitySwitch(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "slot ?1")
	d, err := Open(ctx, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	a := types.JID{User: "123", Server: types.DefaultUserServer, Device: 3}
	if d.Linked() || d.client.PrePairCallback(a, "", "") {
		t.Fatal("device admitted an unsolicited pairing")
	}
	// Synthetic device fields exercise the real SQL store without connecting.
	dev := d.client.Store
	dev.ID = &a
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := dev.Save(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(ctx, dir, "456@s.whatsapp.net"); !errors.Is(err, ErrIdentity) {
		t.Fatalf("wrong identity accepted %v %v", bad != nil, err)
	}
	d, err = Open(ctx, dir, "123@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !d.Linked() || d.client.Store.GetJID() != a || d.Identity() != "123@s.whatsapp.net" {
		t.Fatal("device lost")
	}
}

func TestLoginOutlivesPairRequest(t *testing.T) {
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, err := Open(request, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan wa.QRChannelItem, 2)
	ch <- wa.QRChannelItem{Event: wa.QRChannelEventCode, Code: "test", Timeout: time.Minute}
	ch <- wa.QRChannelSuccess
	close(ch)
	var socket context.Context
	err = d.pair(request, ch, func([]byte) error { return nil }, func(ctx context.Context) error { socket = ctx; return nil })
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if socket.Err() != nil {
		t.Fatal("pair request cancelled login")
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	if socket.Err() == nil {
		t.Fatal("close left socket alive")
	}
}

func TestPairingWindow(t *testing.T) {
	d, err := Open(t.Context(), t.TempDir(), "123@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	a := types.JID{User: "123", Server: types.DefaultUserServer, Device: 8}
	b := types.JID{User: "456", Server: types.DefaultUserServer}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.window(ctx, time.Now().Add(time.Minute))
	if d.client.PrePairCallback(b, "", "") || !d.client.PrePairCallback(a, "", "") {
		t.Fatal("identity check")
	}
	cancel()
	if d.client.PrePairCallback(a, "", "") {
		t.Fatal("cancelled pairing accepted")
	}
	d.window(t.Context(), time.Now().Add(-time.Second))
	if d.client.PrePairCallback(a, "", "") {
		t.Fatal("expired pairing accepted")
	}
}

func TestPrivateDisplayOnce(t *testing.T) {
	ch := make(chan wa.QRChannelItem, 2)
	ch <- wa.QRChannelItem{Event: wa.QRChannelEventCode, Code: "synthetic", Timeout: time.Minute}
	ch <- wa.QRChannelSuccess
	close(ch)
	d, err := Open(t.Context(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	count := 0
	err = d.display(t.Context(), ch, func(png []byte) error {
		count++
		if len(png) < 8 || string(png[:8]) != "\x89PNG\r\n\x1a\n" {
			t.Fatal("missing PNG")
		}
		return nil
	})
	if err != nil || count != 1 {
		t.Fatalf("display: %d %v", count, err)
	}
}

func TestRotationAndCancellationEndDisplay(t *testing.T) {
	for _, reason := range []string{"rotation", "cancel", "display error"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d, err := Open(ctx, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ch := make(chan wa.QRChannelItem, 2)
			ch <- wa.QRChannelItem{Event: wa.QRChannelEventCode, Code: "synthetic", Timeout: time.Minute}
			if reason == "rotation" {
				ch <- wa.QRChannelItem{Event: wa.QRChannelEventCode, Code: "second", Timeout: time.Minute}
			} else {
				ch <- wa.QRChannelSuccess
			}
			close(ch)
			count := 0
			err = d.display(ctx, ch, func([]byte) error {
				count++
				if reason == "cancel" {
					cancel()
				}
				if reason == "display error" {
					return errors.New("private display details")
				}
				return nil
			})
			if err != ErrPairing || count != 1 {
				t.Fatalf("display: %d %v", count, err)
			}
			if d.client.PrePairCallback(types.JID{User: "123", Server: types.DefaultUserServer}, "", "") {
				t.Fatal("pairing still open")
			}
		})
	}
}
