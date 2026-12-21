// mautrix-discord - A Matrix-Discord puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/mediaproxy"

	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/msgconv"
)

var (
	_ bridgev2.DirectMediableNetwork = (*DiscordConnector)(nil)
)

func (d *DiscordConnector) Download(
	ctx context.Context,
	mediaID networkid.MediaID,
	params map[string]string,
) (mediaproxy.GetMediaResponse, error) {
	forceDisableProxy := params["fi.mau.discord.force_disable_proxy"] == "true"
	if len(mediaID) > 0 {
		switch discordid.DirectMediaType(mediaID[0]) {
		case discordid.DirectMediaTypeAvatar:
			avatar, err := discordid.ParseAvatarMediaID(mediaID)
			if err != nil {
				return nil, fmt.Errorf("failed to parse avatar media id for download: %w", err)
			}
			return d.downloadURL(ctx, avatar.URL(), time.Time{}, forceDisableProxy)
		case discordid.DirectMediaTypeSticker:
			sticker, err := discordid.ParseStickerMediaID(mediaID)
			if err != nil {
				return nil, fmt.Errorf("failed to parse sticker media id for download: %w", err)
			}
			return d.downloadURL(ctx, sticker.URL(), time.Time{}, forceDisableProxy)
		}
	}
	info, err := discordid.ParseMediaID(mediaID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse media id for download: %w", err)
	}
	return d.downloadAttachment(ctx, info, forceDisableProxy)
}

func (d *DiscordConnector) SetUseDirectMedia() {
	d.MsgConv.DirectMedia = true
}

func (d *DiscordConnector) downloadAttachment(
	ctx context.Context,
	info *discordid.MediaInfo,
	forceDisableProxy bool,
) (mediaproxy.GetMediaResponse, error) {
	downloadURL, expiresAt, err := d.resolveAttachmentURL(ctx, info)
	if err != nil {
		return nil, fmt.Errorf("failed to refresh attachment url for download: %w", err)
	}
	if expiresAt.IsZero() {
		// A zero expiry becomes effectively immutable caching in mediaproxy.
		// Unknown expiry is safer as no-store for now.
		expiresAt = time.Now()
	}
	return d.downloadURL(ctx, downloadURL, expiresAt, forceDisableProxy)
}

func (d *DiscordConnector) downloadURL(
	ctx context.Context,
	downloadURL string,
	expiresAt time.Time,
	forceDisableProxy bool,
) (mediaproxy.GetMediaResponse, error) {
	if !d.Config.ProxyDirectMedia || forceDisableProxy {
		return &mediaproxy.GetMediaResponseURL{
			URL:       downloadURL,
			ExpiresAt: expiresAt,
		}, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare media download request: %w", err)
	}
	for key, value := range discordgo.DroidDownloadHeaders {
		req.Header.Set(key, value)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download media: %w", err)
	} else if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("failed to download media: unexpected status code %d", resp.StatusCode)
	}
	return &mediaproxy.GetMediaResponseData{
		Reader:        resp.Body,
		ContentType:   resp.Header.Get("Content-Type"),
		ContentLength: max(resp.ContentLength, 0),
	}, nil
}

func (d *DiscordConnector) resolveAttachmentURL(ctx context.Context, info *discordid.MediaInfo) (url string, expires time.Time, err error) {
	if entry, ok := d.attachmentCache.Get(info.MediaInfoV1); ok {
		return entry.URL, entry.Expiry, nil
	}

	url, expiresAt, err := d.refreshAttachmentURL(ctx, info)
	if err != nil {
		return "", time.Time{}, err
	}

	d.attachmentCache.Insert(info, url)
	return url, expiresAt, nil
}

func (d *DiscordConnector) refreshAttachmentURL(
	ctx context.Context,
	info *discordid.MediaInfo,
) (url string, expires time.Time, err error) {
	log := zerolog.Ctx(ctx).With().Str("action", "refresh attachment url").Logger()
	ctx = log.WithContext(ctx)

	login, err := d.Bridge.GetExistingUserLoginByID(ctx, info.UserLoginID)
	if err != nil {
		return "", time.Time{}, err
	} else if login == nil {
		return "", time.Time{}, mautrix.MNotFound.WithMessage("Direct media login not found")
	}

	client, ok := login.Client.(*DiscordClient)
	if !ok || client == nil || !client.IsLoggedIn() {
		return "", time.Time{}, mautrix.MNotFound.WithMessage("Direct media login is not connected")
	}

	channelID := info.ChannelID
	messageID := info.MessageID
	attachmentID := info.AttachmentID

	parentChannelID := channelID
	threadChannelID := ""
	threadInfo, err := d.DB.Thread.GetByThreadChannelID(ctx, string(info.UserLoginID), channelID)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to query thread info: %w", err)
	} else if threadInfo != nil {
		parentChannelID = threadInfo.ParentChannelID
		threadChannelID = threadInfo.ThreadChannelID
	}

	var requestOptions []discordgo.RequestOption
	portalKey := discordid.MakeChannelPortalKey(parentChannelID, info.UserLoginID, d.Bridge.Config.SplitPortals)
	portal, err := d.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to query portal for direct media: %w", err)
	} else if portal != nil {
		if meta, ok := portal.Metadata.(*discordid.PortalMetadata); ok {
			requestOptions = append(requestOptions, makeDiscordReferer(meta.GuildID, parentChannelID, threadChannelID))
		}
	} else if threadChannelID == "" {
		// DMs still benefit from @me referers.
		requestOptions = append(requestOptions, makeDiscordReferer("", parentChannelID, ""))
	}

	var messages []*discordgo.Message
	if client.Session.IsUser {
		messages, err = client.Session.ChannelMessages(channelID, 5, "", "", messageID, requestOptions...)
	} else {
		var msg *discordgo.Message
		msg, err = client.Session.ChannelMessage(channelID, messageID, requestOptions...)
		if err == nil && msg != nil {
			messages = []*discordgo.Message{msg}
		}
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to fetch direct media message: %w", err)
	}

	for _, msg := range messages {
		attachments := slices.Concat(msg.Attachments, msgconv.ComponentAttachments(msg))
		for _, snapshot := range msg.MessageSnapshots {
			if snapshot.Message != nil {
				attachments = slices.Concat(attachments, snapshot.Message.Attachments)
			}
		}
		for _, att := range attachments {
			if att.ID == attachmentID {
				expiresAt := normalizeAttachmentExpiry(parseAttachmentExpiryFromURL(att.URL))
				// (Trace is not the default log level, so this is only visible
				// in development scenarios.)
				log.Trace().
					Str("channel_id", channelID).
					Str("message_id", messageID).
					Str("attachment_id", attachmentID).
					Time("expires_at", expiresAt).
					Msg("Resolved direct media attachment URL")
				// TODO(skip): This is ignoring the rest of the attachments.
				return att.URL, expiresAt, nil
			}
		}
	}

	return "", time.Time{}, mautrix.MNotFound.WithMessage("Attachment not found in message")
}

func parseAttachmentExpiryParam(ex string) time.Time {
	tsBytes, err := hex.DecodeString(ex)
	if err != nil || len(tsBytes) != 4 {
		return time.Time{}
	}

	parsedTS := int64(binary.BigEndian.Uint32(tsBytes))
	now := time.Now()
	expiry := time.Unix(parsedTS, 0)
	if expiry.Before(now) || expiry.After(now.Add(365*24*time.Hour)) {
		// Looks to be invalid.
		return time.Time{}
	}
	return expiry
}

func parseAttachmentExpiryFromURL(rawURL string) time.Time {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return time.Time{}
	}

	return parseAttachmentExpiryParam(parsedURL.Query().Get("ex"))
}

func normalizeAttachmentExpiry(expiry time.Time) time.Time {
	// Default to a validity period of 24 hours.
	if expiry.IsZero() {
		return time.Now().Add(24 * time.Hour)
	}

	return expiry
}
