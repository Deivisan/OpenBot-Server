// Channel-picture producer (lane chat_history): the service half
// of channel-picture-v1 over the existing file store
// (ChanExtChannelImages, chan_ext.go) and channel store
// (ChannelStore.SetChanExtChannelImage), mirroring the Bun wire
// producer exactly:
//
//   - route-channels.ts routeChannelImage: the channelId query
//     param is required (identifier bound, else 400), the channel
//     must exist and be visible (404), GET resolves the stored
//     image and requires the ?v= version to match (else 404
//     avatarNotFound) and serves the bytes with the stored mime
//     type; PUT takes the Content-Type mime (415 when not an
//     avatar type), validates the image bytes (400 logoInvalid),
//     then answers the peer channel; DELETE clears the picture
//     and answers the peer channel.
//   - channel-service.ts setImage: resolve the previous file,
//     write the new file, point the channel row at the new URL
//     (removing the new file when the row update fails), remove
//     the previous file, publish the change. Clear (DELETE) runs
//     the same steps with a null image.
//
// What this file deliberately does NOT do: register
// GET/PUT/DELETE /v1/channels/image on the JSON Router. Result
// bodies are JSON and requests carry no Content-Type, so the
// binary route cannot ride the Router honestly (channels.go,
// attachment_extras.go record the same seam gap). The
// coordinator's binary line (a remote REF dispatch, like
// bridge_binary.go serves attachment previews) calls
// GetImage/PutImage/DeleteImage with the peer request (for the
// visibility gate) plus the raw bytes and content type from the
// files channel, and only then may channel-picture-v1 announce
// (WithChatHistoryCapabilities announces it when the three
// routes are served; see chat_history_caps.go). Error texts and
// statuses are the Bun route's (error.team.avatarType /
// logoInvalid / avatarNotFound, error.backend.channelNotFound).
package teamapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// Chat-history channel-picture refusals (Bun source texts).
var (
	chatHistoryPictureTypeInvalid  = &Error{Code: "unsupported_media_type", Message: "Choose a PNG, JPEG, or WebP image.", Status: http.StatusUnsupportedMediaType}
	chatHistoryPictureBytesInvalid = errInvalid("Choose a valid PNG, JPEG, or WebP image up to 512 KB.")
	chatHistoryPictureNotFound     = &Error{Code: "not_found", Message: "Agent avatar not found.", Status: http.StatusNotFound}
)

// ChatHistoryChannelPicture is the channel-picture-v1 producer:
// the file store behind the binary route plus the channel row
// update, with the Bun visibility gate. Zero value is not usable;
// build it with NewChatHistoryChannelPicture. OnChanged, when
// set, fires after a successful put/delete with the channel id
// and its post-change revision (the daemon emits the
// channels-changed bridge event from it, Bun publish parity).
type ChatHistoryChannelPicture struct {
	Channels  *ChannelStore
	Images    *ChanExtChannelImages
	OnChanged func(channelID string, revision int64)
}

// NewChatHistoryChannelPicture builds the producer over the
// shared channel store and its picture file store. Either may be
// nil only in tests of the unwired state (every call then answers
// the honest unsupported 400).
func NewChatHistoryChannelPicture(channels *ChannelStore, images *ChanExtChannelImages, onChanged func(channelID string, revision int64)) *ChatHistoryChannelPicture {
	return &ChatHistoryChannelPicture{Channels: channels, Images: images, OnChanged: onChanged}
}

// chatHistoryPictureChannel resolves and gates one channel for a
// picture call (Bun: id required 400, unknown/invisible 404).
func (s *ChatHistoryChannelPicture) chatHistoryPictureChannel(ctx context.Context, req Request, channelID string) (*Channel, error) {
	if channelID == "" || utf16Len(channelID) > 128 {
		return nil, errInvalid("channelId is required.")
	}
	if s == nil || s.Channels == nil || s.Images == nil {
		return nil, errUnsupported("channel pictures are not served by this host")
	}
	channel, found, err := s.Channels.Get(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !found || !channelVisibleTo(req, channel) {
		return nil, ErrChannelNotFound
	}
	return channel, nil
}

// GetImage serves one channel picture: the stored file for the
// channel's current imageUrl, requiring the caller's version to
// match (Bun GET /v1/channels/image?channelId=&v=).
func (s *ChatHistoryChannelPicture) GetImage(ctx context.Context, req Request, channelID, version string) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	channel, err := s.chatHistoryPictureChannel(ctx, req, channelID)
	if err != nil {
		return nil, "", err
	}
	if channel.ImageURL == nil {
		return nil, "", chatHistoryPictureNotFound
	}
	path, mimeType, resolvedVersion, ok := s.Images.ResolveChanExt(channelID, *channel.ImageURL)
	if !ok || resolvedVersion != version {
		return nil, "", chatHistoryPictureNotFound
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", chatHistoryPictureNotFound
		}
		return nil, "", fmt.Errorf("chat_history: read channel image: %w", err)
	}
	return data, mimeType, nil
}

// PutImage stores one channel picture (Bun PUT: Content-Type
// mime first — parameters after ';' are dropped like the Bun
// route — then the validated bytes) and answers the peer channel
// wire. The previous file is removed only after the row points
// at the new URL; a failed row update removes the new file
// (Bun setImage parity).
func (s *ChatHistoryChannelPicture) PutImage(ctx context.Context, req Request, channelID, contentType string, data []byte) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	channel, err := s.chatHistoryPictureChannel(ctx, req, channelID)
	if err != nil {
		return nil, err
	}
	mimeType := strings.TrimSpace(strings.Split(contentType, ";")[0])
	if !chanExtValidAvatarMime(mimeType) {
		return nil, chatHistoryPictureTypeInvalid
	}
	if !chanExtValidAvatarImage(mimeType, data) {
		return nil, chatHistoryPictureBytesInvalid
	}
	var previousPath string
	if channel.ImageURL != nil {
		if path, _, _, ok := s.Images.ResolveChanExt(channelID, *channel.ImageURL); ok {
			previousPath = path
		}
	}
	writtenPath, imageURL, err := s.Images.WriteChanExt(ctx, channelID, mimeType, data)
	if err != nil {
		return nil, fmt.Errorf("chat_history: write channel image: %w", err)
	}
	updated, err := s.Channels.SetChanExtChannelImage(ctx, channelID, &imageURL)
	if err != nil {
		_ = s.Images.RemoveChanExt(writtenPath)
		return nil, err
	}
	if previousPath != "" && previousPath != writtenPath {
		_ = s.Images.RemoveChanExt(previousPath)
	}
	if s.OnChanged != nil {
		s.OnChanged(channelID, updated.Revision)
	}
	return channelWire(updated)
}

// DeleteImage clears the channel picture (Bun DELETE -> setImage
// null) and answers the peer channel wire. The previous file is
// removed after the row update.
func (s *ChatHistoryChannelPicture) DeleteImage(ctx context.Context, req Request, channelID string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	channel, err := s.chatHistoryPictureChannel(ctx, req, channelID)
	if err != nil {
		return nil, err
	}
	var previousPath string
	if channel.ImageURL != nil {
		if path, _, _, ok := s.Images.ResolveChanExt(channelID, *channel.ImageURL); ok {
			previousPath = path
		}
	}
	updated, err := s.Channels.SetChanExtChannelImage(ctx, channelID, nil)
	if err != nil {
		return nil, err
	}
	if previousPath != "" {
		_ = s.Images.RemoveChanExt(previousPath)
	}
	if s.OnChanged != nil {
		s.OnChanged(channelID, updated.Revision)
	}
	return channelWire(updated)
}
