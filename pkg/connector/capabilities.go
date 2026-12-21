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
	"fmt"
	"slices"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mau.fi/util/ffmpeg"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-discord/pkg/discordid"
)

var DiscordGeneralCaps = &bridgev2.NetworkGeneralCapabilities{
	// Aggressive ghost info updates let us refresh ghost profiles during
	// backfill and when handling incoming messages, edits, and reactions.
	// Otherwise, mautrix skips updating ghosts that already have a name and
	// avatar set[1].
	//
	// Also, generally, it is cheap for DiscordClient's GetUserInfo to be
	// called as it should mostly hit the user cache. Otherwise, it asks
	// Discord's REST API for the user, which the first-party client itself
	// does fairly liberally. Regardless, no Matrix calls occur if the profile
	// didn't actually change, as Mautrix diffs.
	//
	// [1]: https://github.com/mautrix/go/blob/2b8e6caf43bea108e7fccacfa793fe46069ce3a8/bridgev2/ghost.go#L295
	AggressiveUpdateInfo: true,
	TypingRepeatInterval: 5 * time.Second,

	Provisioning: bridgev2.ProvisioningCapabilities{
		ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
			CreateDM:       true,
			LookupUsername: true,
			ContactList:    true,
			Search:         true,
		},
		GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
			"group": {
				TypeDescription: "a group DM",
				Name:            bridgev2.GroupFieldCapability{Allowed: true, MaxLength: 100},
				Participants:    bridgev2.GroupFieldCapability{Allowed: true, Required: true, MinLength: 1, MaxLength: 9},
			},
		},
		ProfileUpdate: true,
	},
}

func (d *DiscordConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return DiscordGeneralCaps
}

func (d *DiscordConnector) GetBridgeInfoVersion() (info, caps int) {
	return 1, 9
}

/*func supportedIfFFmpeg() event.CapabilitySupportLevel {
	if ffmpeg.Supported() {
		return event.CapLevelPartialSupport
	}
	return event.CapLevelRejected
}*/

func capID() string {
	base := "fi.mau.discord.capabilities.2026_12_16"
	if ffmpeg.Supported() {
		return base + "+ffmpeg"
	}
	return base
}

const MaxTextLength = 2000
const MaxTextLengthNitro = 4000

const MaxFileSize = 10 * 1024 * 1024

func userMaxFileSize(premiumType discordgo.UserPremiumType) int64 {
	switch premiumType {
	case discordgo.UserPremiumTypeNitroClassic, discordgo.UserPremiumTypeNitroBasic:
		return 50 * 1024 * 1024
	case discordgo.UserPremiumTypeNitro:
		return 500 * 1024 * 1024
	default:
		return MaxFileSize
	}
}

func guildMaxFileSize(guild *discordgo.Guild) int64 {
	if guild == nil {
		return MaxFileSize
	} else if slices.Contains(guild.Features, "MAX_FILE_SIZE_100_MB") {
		return 100 * 1024 * 1024
	} else if slices.Contains(guild.Features, "MAX_FILE_SIZE_50_MB") {
		return 50 * 1024 * 1024
	}
	return MaxFileSize
}

var discordCaps = &event.RoomFeatures{
	ID:       capID(),
	Reply:    event.CapLevelFullySupported,
	Reaction: event.CapLevelFullySupported,
	Edit:     event.CapLevelFullySupported,
	Delete:   event.CapLevelFullySupported,

	PollResultsAPI: true,

	MarkAsUnread: true,

	Formatting: event.FormattingFeatureMap{
		event.FmtBold:               event.CapLevelFullySupported,
		event.FmtItalic:             event.CapLevelFullySupported,
		event.FmtStrikethrough:      event.CapLevelFullySupported,
		event.FmtInlineCode:         event.CapLevelFullySupported,
		event.FmtCodeBlock:          event.CapLevelFullySupported,
		event.FmtSyntaxHighlighting: event.CapLevelFullySupported,
		event.FmtBlockquote:         event.CapLevelFullySupported,
		event.FmtInlineLink:         event.CapLevelFullySupported,
		event.FmtUserLink:           event.CapLevelFullySupported,
		event.FmtRoomLink:           event.CapLevelUnsupported, // TODO: Support.
		event.FmtEventLink:          event.CapLevelUnsupported, // TODO: Support.
		event.FmtAtRoomMention:      event.CapLevelUnsupported, // TODO: Support.
		event.FmtUnorderedList:      event.CapLevelFullySupported,
		event.FmtOrderedList:        event.CapLevelFullySupported,
		event.FmtListStart:          event.CapLevelFullySupported,
		event.FmtListJumpValue:      event.CapLevelUnsupported,
		event.FmtCustomEmoji:        event.CapLevelUnsupported, // TODO: Support.
		event.FmtSpoiler:            event.CapLevelFullySupported,
		event.FmtSpoilerReason:      event.CapLevelPartialSupport,
	},
	File: event.FileFeatureMap{
		event.MsgImage: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/jpeg": event.CapLevelFullySupported,
				"image/png":  event.CapLevelFullySupported,
				"image/gif":  event.CapLevelFullySupported,
				"image/webp": event.CapLevelFullySupported,
				"image/*":    event.CapLevelPartialSupport,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
		event.MsgVideo: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"video/mp4":  event.CapLevelFullySupported,
				"video/webm": event.CapLevelFullySupported,
				"video/*":    event.CapLevelPartialSupport,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
		event.MsgAudio: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"audio/mpeg": event.CapLevelFullySupported,
				"audio/webm": event.CapLevelFullySupported,
				"audio/wav":  event.CapLevelFullySupported,
				"audio/*":    event.CapLevelPartialSupport,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
		event.CapMsgVoice: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"audio/ogg; codecs=opus":  event.CapLevelFullySupported,
				"audio/ogg":               event.CapLevelFullySupported,
				"audio/webm; codecs=opus": event.CapLevelFullySupported,
				"audio/webm":              event.CapLevelFullySupported,
				"audio/*":                 event.CapLevelPartialSupport,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
		event.MsgFile: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"*/*": event.CapLevelFullySupported,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
		event.CapMsgSticker: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/png":         event.CapLevelFullySupported,
				"image/apng":        event.CapLevelFullySupported,
				"image/gif":         event.CapLevelFullySupported,
				"image/webp":        event.CapLevelFullySupported,
				"video/lottie+json": event.CapLevelPartialSupport,
				"image/*":           event.CapLevelPartialSupport,
			},
			MaxSize: MaxFileSize,
		},
		event.CapMsgGIF: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/gif": event.CapLevelFullySupported,
			},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxFileSize,
		},
	},
	LocationMessage: event.CapLevelUnsupported,
	MaxTextLength:   MaxTextLength,
	Thread:          event.CapLevelPartialSupport,
}

var discordNonGuildCaps *event.RoomFeatures
var discordDMCaps *event.RoomFeatures

func init() {
	discordNonGuildCaps = discordCaps.Clone()
	discordNonGuildCaps.ID += "+private"
	discordNonGuildCaps.Thread = event.CapLevelUnsupported
	discordNonGuildCaps.DeleteChat = true

	discordDMCaps = discordCaps.Clone()
	discordDMCaps.ID += "+dm"
	discordDMCaps.BlockUser = true
	discordDMCaps.DeleteChat = true
	discordDMCaps.MessageRequest = &event.MessageRequestFeatures{
		AcceptWithButton:  event.CapLevelFullySupported,
		AcceptWithMessage: event.CapLevelPartialSupport,
	}
	discordDMCaps.Thread = event.CapLevelUnsupported
}

func (d *DiscordClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	guildID := portal.Metadata.(*discordid.PortalMetadata).GuildID
	caps := discordCaps
	if portal.RoomType == database.RoomTypeDM {
		caps = discordDMCaps
	} else if guildID == "" {
		caps = discordNonGuildCaps
	}
	return d.withAccountLimits(caps, guildID)
}

func (d *DiscordClient) withAccountLimits(caps *event.RoomFeatures, guildID string) *event.RoomFeatures {
	if d.Session == nil || d.Session.State == nil {
		return caps
	}
	maxText := MaxTextLength
	maxFileSize := int64(MaxFileSize)
	d.Session.State.RLock()
	if user := d.Session.State.User; user != nil {
		if user.PremiumType == discordgo.UserPremiumTypeNitro {
			maxText = MaxTextLengthNitro
		}
		maxFileSize = userMaxFileSize(user.PremiumType)
	}
	d.Session.State.RUnlock()
	if guildID != "" {
		guild, _ := d.Session.State.Guild(guildID)
		maxFileSize = max(maxFileSize, guildMaxFileSize(guild))
	}
	if maxText == MaxTextLength && maxFileSize == MaxFileSize {
		return caps
	}
	caps = caps.Clone()
	caps.ID += fmt.Sprintf("+limits_%d_%d", maxText, maxFileSize)
	caps.MaxTextLength = maxText
	for _, file := range caps.File {
		file.MaxSize = maxFileSize
		if file.MaxCaptionLength > 0 {
			file.MaxCaptionLength = maxText
		}
	}
	return caps
}
