package teamapi

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
)

// Hermetic tests for the channel-picture producer
// (chat_history_picture.go) over a temp SQLite channel store and
// a temp picture file store. No Router binary route is involved:
// the service is what the coordinator's binary REF dispatch will
// call, mirroring route-channels.ts routeChannelImage.

func TestChatHistoryChannelPictureService(t *testing.T) {
	ctx := context.Background()
	router, channelStore, _ := openChannelRouter(t, ChannelsDeps{})
	saveChannel(t, router, "c1", channelDraftBasic)

	var changed []string
	images := NewChanExtChannelImages(t.TempDir())
	svc := NewChatHistoryChannelPicture(channelStore, images, func(id string, _ int64) {
		changed = append(changed, id)
	})
	req := Request{} // local socket: privileged, sees the channel

	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("fake-pixels")...)
	wire, err := svc.PutImage(ctx, req, "c1", "image/png; charset=binary", png)
	if err != nil {
		t.Fatalf("put png: %v", err)
	}
	imageURL, _ := wire["imageUrl"].(string)
	if !strings.HasPrefix(imageURL, "openbot-avatar://channel/c1?v=") || !strings.Contains(imageURL, "&type=image/png") {
		t.Fatalf("put wire imageUrl=%q", imageURL)
	}
	if len(changed) != 1 || changed[0] != "c1" {
		t.Fatalf("changed=%v, want one c1 publish", changed)
	}
	stored, found, err := channelStore.Get(ctx, "c1")
	if err != nil || !found || stored.ImageURL == nil || *stored.ImageURL != imageURL {
		t.Fatalf("stored row: found=%v url=%v err=%v", found, stored.ImageURL, err)
	}
	parsed, err := url.Parse(imageURL)
	if err != nil {
		t.Fatalf("parse imageUrl: %v", err)
	}
	version := parsed.Query().Get("v")
	previousPath, _, resolvedVersion, ok := images.ResolveChanExt("c1", imageURL)
	if !ok || resolvedVersion != version {
		t.Fatalf("resolve put file: ok=%v version=%q", ok, resolvedVersion)
	}

	// GET: wrong version 404s, right version serves the bytes.
	if _, _, err := svc.GetImage(ctx, req, "c1", "not-the-version"); err == nil {
		t.Fatal("wrong version served")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("wrong version err=%v, want 404", err)
	}
	data, mimeType, err := svc.GetImage(ctx, req, "c1", version)
	if err != nil || mimeType != "image/png" || string(data) != string(png) {
		t.Fatalf("get: mime=%q bytes=%q err=%v", mimeType, data, err)
	}

	// PUT refusals: bad mime 415, mismatched bytes 400, and
	// neither touches the stored picture.
	if _, err := svc.PutImage(ctx, req, "c1", "image/gif", png); err == nil {
		t.Fatal("gif mime accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 415 {
		t.Fatalf("gif err=%v, want 415", err)
	}
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00}
	if _, err := svc.PutImage(ctx, req, "c1", "image/png", jpegBytes); err == nil {
		t.Fatal("jpeg bytes under png accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 400 {
		t.Fatalf("mismatched bytes err=%v, want 400", err)
	}

	// A second put replaces the file and removes the first.
	png2 := append(append([]byte{}, png...), '2')
	wire, err = svc.PutImage(ctx, req, "c1", "image/png", png2)
	if err != nil {
		t.Fatalf("put second png: %v", err)
	}
	if _, err := os.Stat(previousPath); !os.IsNotExist(err) {
		t.Fatalf("previous file stat err=%v, want removed", err)
	}
	secondURL, _ := wire["imageUrl"].(string)
	if secondURL == imageURL {
		t.Fatal("second put reused the first URL")
	}

	// DELETE clears the row and removes the file.
	secondPath, _, _, ok := images.ResolveChanExt("c1", secondURL)
	if !ok {
		t.Fatalf("resolve second file from %q", secondURL)
	}
	wire, err = svc.DeleteImage(ctx, req, "c1")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if value, present := wire["imageUrl"]; present && value != nil {
		t.Fatalf("delete wire imageUrl=%v, want absent/null", value)
	}
	if _, err := os.Stat(secondPath); !os.IsNotExist(err) {
		t.Fatalf("deleted file stat err=%v, want removed", err)
	}
	stored, found, err = channelStore.Get(ctx, "c1")
	if err != nil || !found || stored.ImageURL != nil {
		t.Fatalf("row after delete: found=%v url=%v err=%v", found, stored.ImageURL, err)
	}
	if _, _, err := svc.GetImage(ctx, req, "c1", version); err == nil {
		t.Fatal("get after delete served")
	}

	// Unknown channel and missing id refusals.
	if _, err := svc.DeleteImage(ctx, req, "ghost"); err == nil {
		t.Fatal("unknown channel deleted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("unknown channel err=%v, want 404", err)
	}
	if _, err := svc.DeleteImage(ctx, req, ""); err == nil {
		t.Fatal("empty channel id accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 400 {
		t.Fatalf("empty id err=%v, want 400", err)
	}
}

func TestChatHistoryChannelPictureUnwired(t *testing.T) {
	ctx := context.Background()
	svc := NewChatHistoryChannelPicture(nil, nil, nil)
	if _, err := svc.DeleteImage(ctx, Request{}, "c1"); err == nil {
		t.Fatal("unwired service answered")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 400 {
		t.Fatalf("unwired err=%v, want honest 400", err)
	}
	// A nil service must not panic either.
	var nilSvc *ChatHistoryChannelPicture
	if _, err := nilSvc.DeleteImage(ctx, Request{}, "c1"); err == nil {
		t.Fatal("nil service answered")
	}
}
