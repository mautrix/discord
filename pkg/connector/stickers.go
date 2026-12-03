// mautrix-discord - A Matrix-Discord puppeting bridge.
// Copyright (C) 2026 Killian Lelong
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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-discord/pkg/msgconv"
)

const (
	standardStickerPackURLPrefix = "discord://sticker-packs/"
	guildStickerPackURLPrefix    = "discord://guilds/"
	guildStickerPackURLSuffix    = "/stickers"

	// https://github.com/discord/discord-api-docs/blob/main/developers/topics/opcodes-and-status-codes.mdx
	errCodeNoStickerPermission = 50600
)

var (
	_ bridgev2.StickerImportingNetworkAPI = (*DiscordClient)(nil)

	errStickerGone = errors.New("sticker no longer available")
)

func guildStickerPackURL(guildID string) string {
	return guildStickerPackURLPrefix + guildID + guildStickerPackURLSuffix
}

func (d *DiscordConnector) getStandardStickerPacks(ctx context.Context, session *discordgo.Session) ([]*discordgo.StickerPack, error) {
	d.stickerPacksLock.Lock()
	packs, err, age := d.stickerPacks, d.stickerPacksErr, time.Since(d.stickerPacksFetchedAt)
	d.stickerPacksLock.Unlock()
	if (err == nil && age < 24*time.Hour) || (err != nil && age < time.Minute) {
		return packs, err
	}
	endpoint := discordgo.EndpointAPI + "sticker-packs"
	var resp struct {
		StickerPacks []*discordgo.StickerPack `json:"sticker_packs"`
	}
	data, err := session.RequestWithBucketID(http.MethodGet, endpoint, nil, endpoint, discordgo.WithContext(ctx))
	if err == nil {
		err = json.Unmarshal(data, &resp)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		err = fmt.Errorf("failed to fetch Discord sticker packs: %w", err)
	}
	d.stickerPacksLock.Lock()
	defer d.stickerPacksLock.Unlock()
	if err != nil && d.stickerPacks != nil {
		resp.StickerPacks = d.stickerPacks
	}
	d.stickerPacks, d.stickerPacksErr, d.stickerPacksFetchedAt = resp.StickerPacks, err, time.Now()
	return resp.StickerPacks, err
}

func (d *DiscordConnector) stickerPackURL(ctx context.Context, session *discordgo.Session, stickerID string) string {
	if session == nil {
		return ""
	}
	if session.State != nil {
		session.State.RLock()
		for _, guild := range session.State.Guilds {
			if slices.ContainsFunc(guild.Stickers, func(s *discordgo.Sticker) bool { return s.ID == stickerID }) {
				session.State.RUnlock()
				return guildStickerPackURL(guild.ID)
			}
		}
		session.State.RUnlock()
	}
	packs, err := d.getStandardStickerPacks(ctx, session)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get standard sticker packs")
	}
	for _, pack := range packs {
		if slices.ContainsFunc(pack.Stickers, func(s *discordgo.Sticker) bool { return s.ID == stickerID }) {
			return standardStickerPackURLPrefix + pack.ID
		}
	}
	return ""
}

func isStickerRejection(err error) bool {
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Message == nil {
		return false
	}
	switch restErr.Message.Code {
	case discordgo.ErrCodeInvalidStickerSent, discordgo.ErrCodeUnknownSticker, errCodeNoStickerPermission:
		return true
	}
	return false
}

// packCoverSticker skips Lottie stickers because ImagePackMetadata.AvatarURL has no mimetype.
func packCoverSticker(stickers []*discordgo.Sticker, coverID string) *discordgo.Sticker {
	var fallback *discordgo.Sticker
	for _, sticker := range stickers {
		if sticker.FormatType == discordgo.StickerFormatTypeLottie || msgconv.StickerMimeType(sticker.FormatType) == "" {
			continue
		}
		if sticker.ID == coverID {
			return sticker
		}
		if fallback == nil {
			fallback = sticker
		}
	}
	return fallback
}

func (d *DiscordClient) ListImagePacks(ctx context.Context) ([]*event.ImagePackMetadata, error) {
	if !d.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}
	var packs []*event.ImagePackMetadata
	var covers []*discordgo.Sticker
	addPack := func(name, url string, cover *discordgo.Sticker) {
		packs = append(packs, &event.ImagePackMetadata{
			DisplayName: name,
			Usage:       []event.ImagePackUsage{event.ImagePackUsageSticker},
			BridgedPack: &event.BridgedStickerPack{Network: "discord", URL: url},
		})
		covers = append(covers, cover)
	}
	standardPacks, err := d.connector.getStandardStickerPacks(ctx, d.Session)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to list standard sticker packs")
	}
	for _, pack := range standardPacks {
		addPack(pack.Name, standardStickerPackURLPrefix+pack.ID, packCoverSticker(pack.Stickers, pack.CoverStickerID))
	}
	d.Session.State.RLock()
	for _, guild := range d.Session.State.Guilds {
		if len(guild.Stickers) > 0 {
			addPack(guild.Name, guildStickerPackURL(guild.ID), packCoverSticker(guild.Stickers, ""))
		}
	}
	d.Session.State.RUnlock()
	if len(packs) == 0 && err != nil {
		return nil, err
	}
	for i, cover := range covers {
		if cover != nil {
			packs[i].AvatarURL, _ = d.connector.stickerMXC(ctx, cover, msgconv.StickerMimeType(cover.FormatType), false)
		}
	}
	return packs, nil
}

func (d *DiscordClient) DownloadImagePack(ctx context.Context, url string) (*bridgev2.ImportedImagePack, error) {
	if !d.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}
	var name, shortcode, coverID string
	var stickers []*discordgo.Sticker
	if packID, ok := strings.CutPrefix(url, standardStickerPackURLPrefix); ok && packID != "" {
		packs, err := d.connector.getStandardStickerPacks(ctx, d.Session)
		if err != nil && len(packs) == 0 {
			return nil, err
		}
		for _, pack := range packs {
			if pack.ID == packID {
				name, shortcode, stickers, coverID = pack.Name, "discord_"+pack.ID, pack.Stickers, pack.CoverStickerID
				break
			}
		}
	} else if guildID, ok := strings.CutPrefix(url, guildStickerPackURLPrefix); ok {
		if guildID, ok = strings.CutSuffix(guildID, guildStickerPackURLSuffix); ok && guildID != "" {
			d.Session.State.RLock()
			for _, guild := range d.Session.State.Guilds {
				if guild.ID == guildID {
					name, shortcode, stickers = guild.Name, "discord_guild_"+guild.ID, slices.Clone(guild.Stickers)
					break
				}
			}
			d.Session.State.RUnlock()
		}
	}
	if len(stickers) == 0 {
		return nil, mautrix.MNotFound.WithMessage("Discord sticker pack not found")
	}
	cover := packCoverSticker(stickers, coverID)
	pack := &bridgev2.ImportedImagePack{
		Shortcode: shortcode,
		Content: &event.ImagePackEventContent{
			Images: make(map[string]*event.ImagePackImage, len(stickers)),
			Metadata: event.ImagePackMetadata{
				DisplayName: name,
				Usage:       []event.ImagePackUsage{event.ImagePackUsageSticker},
				BridgedPack: &event.BridgedStickerPack{Network: "discord", URL: url},
			},
		},
	}
	for _, sticker := range stickers {
		mimeType := msgconv.StickerMimeType(sticker.FormatType)
		if mimeType == "" {
			zerolog.Ctx(ctx).Warn().Int("sticker_format", int(sticker.FormatType)).Str("sticker_id", sticker.ID).Msg("Skipping Discord sticker with unknown format")
			continue
		}
		mxc, err := d.connector.stickerMXC(ctx, sticker, mimeType, true)
		if errors.Is(err, errStickerGone) {
			zerolog.Ctx(ctx).Warn().Err(err).Str("sticker_id", sticker.ID).Msg("Skipping unavailable Discord sticker")
			continue
		} else if err != nil {
			return nil, err
		}
		if sticker.FormatType != discordgo.StickerFormatTypeLottie &&
			(pack.Content.Metadata.AvatarURL == "" || (cover != nil && sticker.ID == cover.ID)) {
			pack.Content.Metadata.AvatarURL = mxc
		}
		pack.Content.Images[sticker.ID] = &event.ImagePackImage{
			URL: mxc, Body: sticker.Name,
			Info: &event.FileInfo{
				MimeType: mimeType, Width: msgconv.DiscordStickerSize, Height: msgconv.DiscordStickerSize,
				BridgedSticker: &event.BridgedSticker{Network: "discord", ID: sticker.ID, PackURL: url},
			},
		}
	}
	if len(pack.Content.Images) == 0 {
		return nil, mautrix.MNotFound.WithMessage("Discord sticker pack is empty")
	}
	return pack, nil
}

func (d *DiscordConnector) stickerMXC(ctx context.Context, sticker *discordgo.Sticker, mimeType string, download bool) (id.ContentURIString, error) {
	if d.MsgConv.DirectMedia {
		return d.MsgConv.StickerDirectMediaMXC(ctx, sticker.ID, sticker.FormatType)
	}
	dbKey := database.Key(fmt.Sprintf("stickercache:%s:%d", sticker.ID, sticker.FormatType))
	if cached := d.Bridge.DB.KV.Get(ctx, dbKey); cached != "" {
		return id.ContentURIString(cached), nil
	} else if !download {
		return "", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sticker.URL(), nil)
	if err != nil {
		return "", fmt.Errorf("failed to prepare sticker request: %w", err)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download sticker %s: %w", sticker.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return "", fmt.Errorf("%w: HTTP %d", errStickerGone, resp.StatusCode)
	} else if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download sticker %s: got HTTP %d", sticker.ID, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, d.MsgConv.MaxFileSize+1))
	if err != nil {
		return "", fmt.Errorf("failed to read sticker %s: %w", sticker.ID, err)
	} else if int64(len(data)) > d.MsgConv.MaxFileSize {
		return "", fmt.Errorf("sticker %s exceeds max file size: %w", sticker.ID, bridgev2.ErrMediaTooLarge)
	}
	mxc, _, err := d.Bridge.Bot.UploadMedia(ctx, "", data, "", mimeType)
	if err != nil {
		return "", fmt.Errorf("failed to upload sticker %s: %w", sticker.ID, err)
	}
	d.Bridge.DB.KV.Set(ctx, dbKey, string(mxc))
	return mxc, nil
}
